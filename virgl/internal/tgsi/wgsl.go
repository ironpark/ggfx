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
	case FileAddr:
		return fmt.Sprintf("a%d", index), nil
	}
	return "", fmt.Errorf("tgsi: register %s[%d] has no WGSL name", file, index)
}

// swizzleText returns the four letters of a swizzle, such as "xyzw".
func swizzleText(sw [4]uint8) string {
	const letters = "xyzw"
	return string([]byte{letters[sw[0]], letters[sw[1]], letters[sw[2]], letters[sw[3]]})
}

// writer holds what the statements of one shader need: the stage, the name and the number of
// vectors of its constant buffer, the swizzle of each sampler view, and the declarations.
type writer struct {
	vertex    bool
	constName string
	consts    int
	views     []Swizzle
	decls     []Decl
	loops     int  // the number of open loops at the instruction that instText writes
	loop      bool // the shader has a loop
	roundBits bool // ROUND calls round_bits also without a loop, see WGSLOptions.ForceRoundBits
	// SNE and FSNE compare without the operator "!=", see WGSLOptions.UnorderedFloatNeq
	unorderedNeq bool
	// F2I and F2U clamp out-of-range and NaN operands in WGSL, see WGSLOptions.ClampFloatToInt
	clampF2I bool
}

// validateIndirect refuses an indirect operand that Parse does not make: a file other than CONST,
// a component above w, an ADDR register without a declaration, or an offset above maxIndex.
func (w writer) validateIndirect(o Operand) error {
	if o.File != FileConst {
		return fmt.Errorf("tgsi: indirect addressing of %s is not supported", o.File)
	}
	if o.AddrComp > 3 {
		return fmt.Errorf("tgsi: component %d of ADDR[%d] is not x, y, z or w", o.AddrComp, o.AddrIndex)
	}
	declared := false
	for _, d := range w.decls {
		if d.File == FileAddr && d.First <= o.AddrIndex && o.AddrIndex <= d.Last {
			declared = true
		}
	}
	if !declared {
		return fmt.Errorf("tgsi: ADDR[%d] is not declared", o.AddrIndex)
	}
	if o.Index < -maxIndex || o.Index > maxIndex {
		return fmt.Errorf("tgsi: indirect offset %d is outside -%d to %d", o.Index, maxIndex, maxIndex)
	}
	return nil
}

// indirectText returns the vec4<u32> that an indirect operand reads. An index at or above the
// number of constant vectors reads (0, 0, 0, 0). The index is unsigned, so a negative index is
// above the number too.
func (w writer) indirectText(o Operand) string {
	index := fmt.Sprintf("a%d.%c", o.AddrIndex, "xyzw"[o.AddrComp])
	switch {
	case o.Index > 0:
		index += fmt.Sprintf(" + %du", o.Index)
	case o.Index < 0:
		index += fmt.Sprintf(" - %du", -o.Index)
	}
	return fmt.Sprintf("select(vec4<u32>(), %s.c[min(%s, %du)], %s < %du)", w.constName, index, w.consts-1, index, w.consts)
}

// operandText returns the WGSL text of a source operand of type typ in parentheses. The swizzle
// applies first, then abs, then neg: "-(abs(in0.xyzw))". An IN register holds floats. Each other
// register holds the 32 bits of each component, and the text reads them as typ.
func (w writer) operandText(o Operand, typ valueType) (string, error) {
	for _, c := range o.Swizzle {
		if c > 3 {
			return "", fmt.Errorf("tgsi: swizzle component %d of %s[%d] is not x, y, z or w", c, o.File, o.Index)
		}
	}
	if typ != typeFloat && (o.Neg || o.Abs) {
		return "", fmt.Errorf("tgsi: %s[%d] is an integer with a sign or an absolute value", o.File, o.Index)
	}
	var base string
	if o.Indirect {
		if err := w.validateIndirect(o); err != nil {
			return "", err
		}
		base = w.indirectText(o)
	} else {
		name, err := regName(o.File, o.Index, w.constName)
		if err != nil {
			return "", err
		}
		base = name
	}
	s := base + "." + swizzleText(o.Swizzle)
	from := "u32"
	if o.File == FileIn {
		from = "f32"
	}
	if to := typeName(typ); to != from {
		s = "bitcast<vec4<" + to + ">>(" + s + ")"
	}
	if o.Abs {
		s = "abs(" + s + ")"
	}
	if o.Neg {
		s = "-(" + s + ")"
	}
	return "(" + s + ")", nil
}

// typeName returns the WGSL name of the component type of typ.
func typeName(typ valueType) string {
	switch typ {
	case typeUint:
		return "u32"
	case typeInt:
		return "i32"
	}
	return "f32"
}

// dotText returns the dot product of the leading components of a and b, splatted to a vector.
// The swizzle selects the components, such as ".xy" for DP2.
func dotText(a, b, swizzle string) string {
	return "vec4<f32>(dot(" + a + swizzle + ", " + b + swizzle + "))"
}

// compareText returns 1.0 where the comparison of a and b holds, and 0.0 elsewhere.
func compareText(a, b, op string) string {
	return selectText("vec4<f32>(0.0)", "vec4<f32>(1.0)", a+" "+op+" "+b)
}

// maskText returns all bits set where the comparison of a and b holds, and 0 elsewhere.
func maskText(a, b, op string) string {
	return selectText("vec4<u32>(0u)", "vec4<u32>(4294967295u)", a+" "+op+" "+b)
}

// shiftText shifts a by the low 5 bits of b, as the TGSI page defines SHL, USHR, and ISHR.
func shiftText(a, b, op string) string {
	return a + " " + op + " (" + b + " & vec4<u32>(31u))"
}

// divideText returns the quotient or the remainder of a and b. The TGSI page defines all bits set for a
// divisor of 0.
func divideText(a, b, op string) string {
	return "select(" + a + " " + op + " " + b + ", vec4<u32>(4294967295u), " + b + " == vec4<u32>(0u))"
}

// scalarText applies the WGSL function name to component x of a and splats the result to a vector.
func scalarText(name, a string) string { return "vec4<f32>(" + name + "(" + a + ".x))" }

// bitsText returns the bits of an expression with a vec4<i32> result.
func bitsText(expr string) string { return "bitcast<vec4<u32>>(" + expr + ")" }

// floatExpr returns the WGSL expression of an opcode with a float result. Each argument is one
// parenthesized operand of the type of the opcode.
func floatExpr(op string, a []string) (string, error) {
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
	case "SEQ":
		return compareText(a[0], a[1], "=="), nil
	case "SNE":
		return compareText(a[0], a[1], "!="), nil
	case "SGT":
		return compareText(a[0], a[1], ">"), nil
	case "SLE":
		return compareText(a[0], a[1], "<="), nil
	case "CMP":
		return "select(" + a[2] + ", " + a[1] + ", " + a[0] + " < vec4<f32>(0.0))", nil
	case "SSG":
		return "select(select(vec4<f32>(0.0), vec4<f32>(-1.0), " + a[0] + " < vec4<f32>(0.0)), vec4<f32>(1.0), " +
			a[0] + " > vec4<f32>(0.0))", nil
	case "DIV":
		return a[0] + " / " + a[1], nil
	case "POW":
		return "vec4<f32>(pow(" + a[0] + ".x, " + a[1] + ".x))", nil
	case "EX2":
		return scalarText("exp2", a[0]), nil
	case "LG2":
		return scalarText("log2", a[0]), nil
	case "SQRT":
		return scalarText("sqrt", a[0]), nil
	case "SIN":
		return scalarText("sin", a[0]), nil
	case "COS":
		return scalarText("cos", a[0]), nil
	case "TRUNC":
		return "trunc(" + a[0] + ")", nil
	case "CEIL":
		return "ceil(" + a[0] + ")", nil
	case "ROUND":
		return "round(" + a[0] + ")", nil
	case "I2F", "U2F":
		return "vec4<f32>(" + a[0] + ")", nil
	case "DDX":
		return "dpdx(" + a[0] + ")", nil
	case "DDY":
		return "dpdy(" + a[0] + ")", nil
	}
	return "", fmt.Errorf("tgsi: opcode %s has no WGSL form", op)
}

// uintExpr returns the WGSL expression of an opcode with a vec4<u32> result. Each argument is one
// parenthesized operand of the type of the opcode.
func uintExpr(op string, a []string) (string, error) {
	switch op {
	case "MOV", "UARL":
		return a[0], nil
	case "FSLT", "ISLT", "USLT":
		return maskText(a[0], a[1], "<"), nil
	case "FSEQ", "USEQ":
		return maskText(a[0], a[1], "=="), nil
	case "FSGE", "ISGE", "USGE":
		return maskText(a[0], a[1], ">="), nil
	case "FSNE", "USNE":
		return maskText(a[0], a[1], "!="), nil
	case "UCMP":
		return "select(" + a[2] + ", " + a[1] + ", " + a[0] + " != vec4<u32>(0u))", nil
	case "AND":
		return a[0] + " & " + a[1], nil
	case "OR":
		return a[0] + " | " + a[1], nil
	case "XOR":
		return a[0] + " ^ " + a[1], nil
	case "NOT":
		return "~" + a[0], nil
	case "UADD":
		return a[0] + " + " + a[1], nil
	case "INEG":
		return "vec4<u32>(0u) - " + a[0], nil
	case "UMUL":
		return a[0] + " * " + a[1], nil
	case "UMAD":
		return a[0] + " * " + a[1] + " + " + a[2], nil
	case "UDIV":
		return divideText(a[0], a[1], "/"), nil
	case "UMOD":
		return divideText(a[0], a[1], "%"), nil
	// The TGSI page gives no result for a divisor of 0. WGSL gives the dividend for "/" and 0 for "%".
	case "IDIV":
		return bitsText(a[0] + " / " + a[1]), nil
	case "MOD":
		return bitsText(a[0] + " % " + a[1]), nil
	case "SHL":
		return shiftText(a[0], a[1], "<<"), nil
	case "USHR":
		return shiftText(a[0], a[1], ">>"), nil
	case "IMIN":
		return bitsText("min(" + a[0] + ", " + a[1] + ")"), nil
	case "IMAX":
		return bitsText("max(" + a[0] + ", " + a[1] + ")"), nil
	case "UMIN":
		return "min(" + a[0] + ", " + a[1] + ")", nil
	case "UMAX":
		return "max(" + a[0] + ", " + a[1] + ")", nil
	case "ISHR":
		return bitsText(shiftText(a[0], bitsText(a[1]), ">>")), nil
	case "IABS":
		return bitsText("abs(" + a[0] + ")"), nil
	case "ISSG":
		return bitsText("sign(" + a[0] + ")"), nil
	case "F2I":
		return bitsText("vec4<i32>(" + a[0] + ")"), nil
	case "F2U":
		return "vec4<u32>(" + a[0] + ")", nil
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

// killText writes the statement of KILL_IF: it discards the pixel when one component of a is below 0.
func killText(a string) string {
	return "  if (any(" + a + " < vec4<f32>(0.0))) { discard; }\n"
}

// instText writes the statements of one instruction. An opcode with a float result computes f, applies
// the swizzle of a texture unit and the clamp, and moves the bits of f to r. An opcode with an integer
// result computes r. Then the instruction stores r. KILL_IF and the block opcodes write their own
// statement.
func (w writer) instText(in Inst) (string, error) {
	want, ok := opSources[in.Op]
	if !ok {
		return "", fmt.Errorf("tgsi: opcode %s has no WGSL form", in.Op)
	}
	if want != len(in.Src) {
		return "", fmt.Errorf("tgsi: %s needs %d sources, got %d", in.Op, want, len(in.Src))
	}
	if err := validateInst(in, w.vertex); err != nil {
		return "", fmt.Errorf("tgsi: %w", err)
	}
	srcType, dstType := typesOf(in)
	if dstType != typeNone && in.Dst.File != FileOut && in.Dst.File != FileTemp && in.Dst.File != FileAddr {
		return "", fmt.Errorf("tgsi: %s destination %s must be OUT, TEMP, or ADDR", in.Op, in.Dst.File)
	}
	args := make([]string, len(in.Src))
	for i, o := range in.Src {
		text, err := w.operandText(o, srcType)
		if err != nil {
			return "", err
		}
		args[i] = text
	}
	switch {
	case in.Op == "KILL_IF":
		return killText(args[0]), nil
	case in.Op == "UIF":
		return flowText(in.Op, args[0]), nil
	case noDestination[in.Op]:
		return flowText(in.Op, ""), nil
	}
	dst, err := regName(in.Dst.File, in.Dst.Index, w.constName)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if dstType == typeFloat {
		var expr, swizzle string
		if textureOps[in.Op] {
			expr = textureExpr(in, w.vertex || w.loops > 0, args[0])
			swizzle = swizzleLine(viewSwizzle(w.views, in.Unit))
		} else if expr, err = w.floatText(in.Op, args); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "  f = %s;\n", expr)
		b.WriteString(swizzle)
		if in.Sat {
			b.WriteString("  f = clamp(f, vec4<f32>(0.0), vec4<f32>(1.0));\n")
		}
		b.WriteString("  r = bitcast<vec4<u32>>(f);\n")
	} else {
		expr, err := w.uintText(in.Op, args)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "  r = %s;\n", expr)
	}
	b.WriteString(storeText(dst, in.Dst.Mask))
	return b.String(), nil
}

// codeText writes the statements of the instructions of s. END writes nothing. Element u of views is
// the swizzle of the view at sampler unit u. The blocks must nest as Parse requires them to. The
// statements inside a block stand two blanks deeper than the block.
func codeText(s *Shader, constName string, views []Swizzle, o WGSLOptions) (string, error) {
	w := writer{vertex: s.Vertex, constName: constName, consts: ConstCount(s), views: views, decls: s.Decls,
		loop: hasLoop(s), roundBits: o.ForceRoundBits, unorderedNeq: o.UnorderedFloatNeq, clampF2I: o.ClampFloatToInt}
	var b strings.Builder
	var open blocks
	for i, in := range s.Code {
		if err := open.step(i, in.Op); err != nil {
			return "", fmt.Errorf("tgsi: %w", err)
		}
		if in.Op == "END" {
			continue
		}
		w.loops = open.loops
		text, err := w.instText(in)
		if err != nil {
			return "", err
		}
		b.WriteString(indentText(text, open.indent(in.Op)))
	}
	if err := open.closed(); err != nil {
		return "", fmt.Errorf("tgsi: %w", err)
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
		fmt.Fprintf(&b, "  let imm%d = vec4<u32>(%s);\n", i, bitsList(v))
	}
	return b.String()
}

// varText declares one variable for each OUT, TEMP, and ADDR register, and the scratch variables r and
// f. Each register holds the 32 bits of each component. A shader with a loop also gets the iteration
// counter that all its loops share, with the value 0.
func varText(s *Shader) (string, error) {
	var b strings.Builder
	for _, file := range []File{FileOut, FileTemp, FileAddr} {
		for _, r := range registers(s, file) {
			name, err := regName(file, r.reg, "")
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "  var %s = vec4<u32>();\n", name)
		}
	}
	if hasLoop(s) {
		fmt.Fprintf(&b, "  var %s = 0u;\n", loopCounter)
	}
	b.WriteString("  var r = vec4<u32>();\n")
	b.WriteString("  var f = vec4<f32>();\n")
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
// A register of InputUint takes the vec4<u32> parameter inNu, and convertText makes inN from it.
func vertexParams(s *Shader, inputs []InputType) string {
	var params []string
	for _, r := range registers(s, FileIn) {
		if inputOf(inputs, r.reg) == InputUint {
			params = append(params, fmt.Sprintf("@location(%d) in%du: vec4<u32>", r.reg, r.reg))
			continue
		}
		params = append(params, fmt.Sprintf("@location(%d) in%d: vec4<f32>", r.reg, r.reg))
	}
	return strings.Join(params, ", ")
}

// convertText writes the conversion of each IN register of InputUint to floats. The conversion keeps
// the value, so the integer 3 becomes 3.0, and the missing components 0 and 1 become 0.0 and 1.0.
func convertText(s *Shader, inputs []InputType) string {
	var b strings.Builder
	for _, r := range registers(s, FileIn) {
		if inputOf(inputs, r.reg) == InputUint {
			fmt.Fprintf(&b, "  let in%d = vec4<f32>(in%du);\n", r.reg, r.reg)
		}
	}
	return b.String()
}

// inputOf returns the input type of IN[reg]. A register without an element of inputs is InputFloat.
func inputOf(inputs []InputType, reg int) InputType {
	if reg < len(inputs) {
		return inputs[reg]
	}
	return InputFloat
}

// validateInputs refuses a list with more types than IN locations and a type that is not known.
func validateInputs(inputs []InputType) error {
	if n := len(inputs); n > maxInputLocation+1 {
		return fmt.Errorf("tgsi: %d input types, at most %d", n, maxInputLocation+1)
	}
	for r, typ := range inputs {
		if typ != InputFloat && typ != InputUint {
			return fmt.Errorf("tgsi: IN[%d] has input type %d, want %d (float) or %d (unsigned integer)",
				r, typ, InputFloat, InputUint)
		}
	}
	return nil
}

// sameLinkage refuses a vertex linkage that does not list the varyings of the shader.
func sameLinkage(s *Shader, l Linkage) error {
	if !sameLinks(l.Vertex, Links(s)) {
		return fmt.Errorf("tgsi: VertexWGSL linkage does not match the varyings of the shader")
	}
	return nil
}

// InputType is the type of the values that a vertex element gives to an IN register of a vertex shader.
type InputType uint8

const (
	// InputFloat is the type of a float format and of a normalized format. The shader reads the floats.
	InputFloat InputType = iota
	// InputUint is the type of an unsigned scaled format. The element gives unsigned integers, and the
	// shader converts each one to a float, so 3 reads as 3.0.
	InputUint
)

// VertexWGSL writes the WGSL text of a vertex shader. The output structure holds the varyings of l,
// which must be the varyings of s. The position lines flip y with sys.x and halve z with sys.y.
// Element u of views is the swizzle of the sampler view at unit u. A unit without an element keeps
// each component. Each IN register reads floats.
func VertexWGSL(s *Shader, l Linkage, views ...Swizzle) (string, error) {
	return VertexWGSLInputs(s, l, nil, views...)
}

// VertexWGSLInputs is VertexWGSL with the input type of each IN register. Element r of inputs is the
// type of IN[r]. A register without an element is InputFloat.
func VertexWGSLInputs(s *Shader, l Linkage, inputs []InputType, views ...Swizzle) (string, error) {
	return VertexWGSLWithOptions(s, l, inputs, WGSLOptions{}, views...)
}

// VertexWGSLWithOptions is VertexWGSLInputs with the options o of the backend that compiles the text.
func VertexWGSLWithOptions(s *Shader, l Linkage, inputs []InputType, o WGSLOptions, views ...Swizzle) (string, error) {
	if err := requireStage(s, true, "VertexWGSL"); err != nil {
		return "", err
	}
	if err := validateInputs(inputs); err != nil {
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
	code, err := codeText(s, "vc", views, o)
	if err != nil {
		return "", err
	}
	vars, err := varText(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "struct VSConst { c: array<vec4<u32>, %d>, sys: vec4<f32> }\n", ConstCount(s))
	b.WriteString("@group(0) @binding(0) var<uniform> vc: VSConst;\n")
	b.WriteString(samplerText(s))
	b.WriteString(vsOutText(l.Vertex))
	b.WriteString(roundHelpers(s, o))
	fmt.Fprintf(&b, "@vertex fn vs_main(%s) -> VSOut {\n", vertexParams(s, inputs))
	b.WriteString(convertText(s, inputs))
	b.WriteString(immText(s))
	b.WriteString(vars)
	b.WriteString("  var out: VSOut;\n")
	b.WriteString(code)
	fmt.Fprintf(&b, "  out.pos = bitcast<vec4<f32>>(%s);\n", outName(positionReg(s)))
	b.WriteString("  out.pos.y *= vc.sys.x;\n")
	b.WriteString("  if (vc.sys.y == 1.0) { out.pos.z = (out.pos.z + out.pos.w) * 0.5; }\n")
	for i, r := range varyingOuts(s) {
		fmt.Fprintf(&b, "  out.v%d = bitcast<vec4<f32>>(%s);\n", i, outName(r.reg))
	}
	b.WriteString("  return out;\n}\n")
	return b.String(), nil
}
