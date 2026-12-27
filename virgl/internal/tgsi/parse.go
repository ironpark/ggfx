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

// Package tgsi parses the TGSI text of shaders that Mesa sends in virgl
// streams. A parsed Shader keeps the declarations, the immediates, and the
// instructions. Parse refuses a register use that has no declaration.
package tgsi

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Limits of one shader. They bound the work of the parser and the compiler.
const (
	maxText  = 1 << 20 // bytes of the whole text
	maxLine  = 1024    // bytes of one line, without its line end
	maxDecls = 256     // DCL lines
	maxImms  = 256     // IMM lines
	maxProps = 64      // PROPERTY lines
	maxName  = 64      // bytes of the name of a property
	maxIndex = 4095    // largest register index
	maxShown = 80      // bytes of a line that an error text shows
)

// maxInsts is the largest number of instructions of one shader, END included. It bounds the time of the HLSL
// compiler for a shader without loops. About 500 MAD instructions took 1.3 seconds of processor time, and
// about 1000 took 3.2 seconds. The largest of 168 shaders captured from an Android 16 guest has 138
// instructions. The limit does not bound the time for a shader with loops: 12 nested loops in 43
// instructions took 28 seconds.
const maxInsts = 512

// fullMask writes all four components. identity reads all four components in order.
const fullMask = 0xf

var identity = [4]uint8{0, 1, 2, 3}

// File is a register file of TGSI text.
type File uint8

// The register files.
const (
	FileIn File = iota
	FileOut
	FileTemp
	FileConst
	FileImm
	FileSysVal
	FileSamp
	FileSview
	FileAddr
)

// fileNames holds the TGSI name of each File, in the order of the constants.
var fileNames = [...]string{"IN", "OUT", "TEMP", "CONST", "IMM", "SV", "SAMP", "SVIEW", "ADDR"}

// fileByName maps each TGSI file name to its File.
var fileByName = func() map[string]File {
	m := make(map[string]File, len(fileNames))
	for i, name := range fileNames {
		m[name] = File(i)
	}
	return m
}()

// String returns the TGSI name of f, such as "TEMP".
func (f File) String() string {
	if int(f) < len(fileNames) {
		return fileNames[f]
	}
	return fmt.Sprintf("File(%d)", uint8(f))
}

// Shader is one parsed TGSI shader.
type Shader struct {
	Vertex     bool
	Properties map[string]int
	Decls      []Decl
	Imms       [][4]float32
	Code       []Inst
}

// Decl is one DCL line. It declares the registers First to Last of File. A declaration of SVIEW
// also names the texture target and the return type, such as 2D and FLOAT.
type Decl struct {
	File     File
	First    int
	Last     int
	Semantic string
	SemIndex int
	Interp   string
	Target   string
	Return   string
}

// Operand is a source register with its swizzle and its sign. An indirect operand reads CONST at an
// index that a program computes: the component AddrComp of ADDR[AddrIndex] plus Index. Only an
// indirect operand can have an Index below 0.
type Operand struct {
	File      File
	Index     int
	Swizzle   [4]uint8 // component of each output: 0 for x to 3 for w
	Neg       bool
	Abs       bool
	Indirect  bool
	AddrIndex int
	AddrComp  uint8
}

// Dst is a destination register with its write mask. Bit 0 is x and bit 3 is w.
type Dst struct {
	File  File
	Index int
	Mask  uint8
}

// Inst is one instruction. END has no operands. KILL_IF and UIF have one source and no destination,
// so their Dst is zero. ELSE, ENDIF, BGNLOOP, BRK, CONT, and ENDLOOP have no operands. A texture
// instruction, TEX or TXB, has one source, the coordinates. It also names the sampler unit, the index
// of its SAMP register, and the target.
type Inst struct {
	Op  string
	Sat bool
	Dst Dst
	Src []Operand

	Unit   int
	Target string
}

// opSources is the number of source operands of each opcode.
var opSources = map[string]int{
	"MOV": 1, "RCP": 1, "RSQ": 1, "FLR": 1, "FRC": 1,
	"ADD": 2, "MUL": 2, "DP2": 2, "DP3": 2, "DP4": 2, "MIN": 2, "MAX": 2, "SLT": 2, "SGE": 2,
	"MAD": 3, "LRP": 3, "CMP": 3,
	"TEX": 1, "TXB": 1,
	"FSLT": 2, "FSEQ": 2, "FSGE": 2, "FSNE": 2, "UCMP": 3,
	"SSG": 1, "DIV": 2, "POW": 2, "EX2": 1,
	"SEQ": 2, "SNE": 2, "SGT": 2, "SLE": 2, "TRUNC": 1, "CEIL": 1, "ROUND": 1,
	"SQRT": 1, "LG2": 1, "SIN": 1, "COS": 1,
	"AND": 2, "OR": 2, "UADD": 2, "I2F": 1, "ISLT": 2, "ISGE": 2, "SHL": 2, "USHR": 2, "IMIN": 2,
	"NOT": 1, "XOR": 2, "INEG": 1, "IABS": 1, "ISSG": 1, "U2F": 1, "F2I": 1, "F2U": 1,
	"UMUL": 2, "UMAD": 3, "UDIV": 2, "UMOD": 2, "IDIV": 2, "MOD": 2,
	"IMAX": 2, "UMAX": 2, "UMIN": 2, "ISHR": 2, "USLT": 2, "USGE": 2, "USEQ": 2, "USNE": 2,
	"UARL": 1, "KILL_IF": 1,
	"UIF": 1, "ELSE": 0, "ENDIF": 0, "BGNLOOP": 0, "BRK": 0, "CONT": 0, "ENDLOOP": 0,
	"DDX": 1, "DDY": 1,
	"END": 0,
}

// textureOps lists the texture opcodes. Each one reads its coordinates, a SAMP register, and a target.
var textureOps = map[string]bool{"TEX": true, "TXB": true}

// textureTargets lists the texture targets of TGSI text.
var textureTargets = map[string]bool{
	"BUFFER": true, "1D": true, "2D": true, "3D": true, "CUBE": true, "RECT": true,
	"SHADOW1D": true, "SHADOW2D": true, "SHADOWRECT": true, "1D_ARRAY": true, "2D_ARRAY": true,
	"SHADOW1D_ARRAY": true, "SHADOW2D_ARRAY": true, "SHADOWCUBE": true, "2D_MSAA": true,
	"2D_ARRAY_MSAA": true, "CUBE_ARRAY": true, "SHADOWCUBE_ARRAY": true,
}

// returnTypes lists the return types of a sampler view.
var returnTypes = map[string]bool{"UNORM": true, "SNORM": true, "SINT": true, "UINT": true, "FLOAT": true}

// semantics lists the semantic names that a DCL line accepts.
var semantics = map[string]bool{
	"POSITION": true, "COLOR": true, "BCOLOR": true, "FOG": true, "PSIZE": true,
	"GENERIC": true, "NORMAL": true, "FACE": true, "EDGEFLAG": true, "PRIMID": true,
	"INSTANCEID": true, "VERTEXID": true, "STENCIL": true, "CLIPDIST": true,
	"CLIPVERTEX": true, "TEXCOORD": true, "PCOORD": true,
}

// interpolations lists the interpolation names. A bare COLOR of an input is an interpolation too.
var interpolations = map[string]bool{"CONSTANT": true, "LINEAR": true, "PERSPECTIVE": true}

// propWords lists the words that a PROPERTY value can take.
var propWords = map[string]int{"UPPER_LEFT": 0, "LOWER_LEFT": 1, "HALF_INTEGER": 0, "INTEGER": 1}

// Parse reads the TGSI text of one shader. The error names the line of the first
// problem and shows the start of that line. The shader keeps copies of its words, so it does not keep
// the memory of text alive.
func Parse(text string) (*Shader, error) {
	if len(text) > maxText {
		first, _, _ := strings.Cut(text, "\n")
		return nil, newError(1, first, fmt.Sprintf("text of %d bytes is above 1 MiB", len(text)))
	}
	p := &parser{sh: &Shader{Properties: make(map[string]int)}}
	var last line
	rest := text
	for num := 1; ; num++ {
		raw, after, more := strings.Cut(rest, "\n")
		l, ok, err := readLine(num, raw)
		if err != nil {
			return nil, err
		}
		if ok {
			if err := p.statement(l); err != nil {
				return nil, newError(l.num, l.raw, err.Error())
			}
			last = l
		}
		if !more {
			return p.finish(last)
		}
		rest = after
	}
}

// line is one non-empty line of the text.
type line struct {
	num  int    // 1-based line number
	raw  string // the line without its line end, as it stands
	text string // raw with tabs read as blanks, and without the blanks at both ends
}

// readLine validates the bytes and the length of one line. The result is false for an empty line.
func readLine(num int, raw string) (line, bool, error) {
	raw = strings.TrimSuffix(raw, "\r")
	if err := validateLine(num, raw); err != nil {
		return line{}, false, err
	}
	text := strings.Trim(strings.ReplaceAll(raw, "\t", " "), " ")
	return line{num: num, raw: raw, text: text}, text != "", nil
}

// validateLine accepts tab, carriage return, and the printable ASCII bytes. It limits the length.
func validateLine(num int, raw string) error {
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c != '\t' && c != '\r' && (c < ' ' || c > '~') {
			return newError(num, raw, fmt.Sprintf("invalid byte %#02x", c))
		}
	}
	if len(raw) > maxLine {
		return newError(num, raw, fmt.Sprintf("line of %d bytes is above %d", len(raw), maxLine))
	}
	return nil
}

// newError returns an error that names the line and shows the first bytes of it.
func newError(num int, raw, msg string) error {
	if len(raw) > maxShown {
		raw = raw[:maxShown]
	}
	return fmt.Errorf("tgsi: line %d: %s in %q", num, msg, raw)
}

// parser holds the state of one Parse call.
type parser struct {
	sh     *Shader
	header bool   // the stage line is read
	ended  bool   // the END line is read
	blocks blocks // the open UIF and BGNLOOP blocks
}

// finish returns the shader when the stage line and the END line exist.
func (p *parser) finish(last line) (*Shader, error) {
	if !p.header {
		return nil, newError(1, "", "want VERT or FRAG")
	}
	if !p.ended {
		return nil, newError(last.num, last.raw, "missing END")
	}
	return p.sh, nil
}

// statement reads one line that readLine accepted.
func (p *parser) statement(l line) error {
	if !p.header {
		return p.stage(l.text)
	}
	if p.ended {
		return errors.New("text after END")
	}
	word, _ := splitWord(l.text)
	switch {
	case word == "PROPERTY":
		return p.property(l.text)
	case word == "DCL":
		return p.decl(l.text)
	case strings.HasPrefix(word, "IMM["):
		return p.imm(l.text)
	case strings.Contains(word, ":"):
		return p.inst(l.text)
	}
	return fmt.Errorf("unknown statement %q", word)
}

// stage reads the first line, which names the shader stage.
func (p *parser) stage(text string) error {
	if text != "VERT" && text != "FRAG" {
		return errors.New("want VERT or FRAG")
	}
	p.sh.Vertex = text == "VERT"
	p.header = true
	return nil
}

// property reads a PROPERTY line.
func (p *parser) property(text string) error {
	f := strings.Fields(text)
	if len(f) != 3 {
		return errors.New("PROPERTY needs a name and a value")
	}
	name, value := f[1], f[2]
	if len(name) > maxName {
		return fmt.Errorf("property name has %d bytes, the limit is %d", len(name), maxName)
	}
	if !validPropName(name) {
		return fmt.Errorf("property name %q is not [A-Z0-9_]+", name)
	}
	if _, dup := p.sh.Properties[name]; dup {
		return fmt.Errorf("property %s given twice", name)
	}
	v, err := propValue(value)
	if err != nil {
		return err
	}
	if len(p.sh.Properties) >= maxProps {
		return fmt.Errorf("more than %d properties", maxProps)
	}
	p.sh.Properties[strings.Clone(name)] = v
	return nil
}

// validPropName reports whether s is a non-empty word of A to Z, 0 to 9, and underscore.
func validPropName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// propValue returns the value of a PROPERTY line: a decimal number or a known word.
func propValue(s string) (int, error) {
	if v, ok := propWords[s]; ok {
		return v, nil
	}
	if !isDigits(s) {
		return 0, fmt.Errorf("property value %q is not a decimal number or a known word", s)
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("property value %q is out of range", s)
	}
	return v, nil
}

// decl reads a DCL line.
func (p *parser) decl(text string) error {
	_, rest := splitWord(text)
	if rest == "" {
		return errors.New("DCL needs a register")
	}
	parts, err := splitOperands(rest)
	if err != nil {
		return err
	}
	d, err := parseDeclHead(parts[0])
	if err != nil {
		return err
	}
	switch d.File {
	case FileSamp:
		if len(parts) > 1 {
			return errors.New("SAMP takes no parts")
		}
	case FileSview:
		if err := parseViewParts(&d, parts[1:]); err != nil {
			return err
		}
	default:
		if err := parseDeclParts(&d, parts[1:]); err != nil {
			return err
		}
	}
	if len(p.sh.Decls) >= maxDecls {
		return fmt.Errorf("more than %d declarations", maxDecls)
	}
	if err := p.rejectOverlap(d); err != nil {
		return err
	}
	p.sh.Decls = append(p.sh.Decls, d)
	return nil
}

// parseViewParts reads the texture target and the return type of a DCL SVIEW line.
func parseViewParts(d *Decl, parts []string) error {
	if len(parts) != 2 {
		return errors.New("SVIEW needs a target and a return type")
	}
	if !textureTargets[parts[0]] {
		return fmt.Errorf("unknown texture target %q", parts[0])
	}
	if !returnTypes[parts[1]] {
		return fmt.Errorf("unknown return type %q", parts[1])
	}
	d.Target, d.Return = strings.Clone(parts[0]), strings.Clone(parts[1])
	return nil
}

// parseDeclHead reads the register of a DCL line, with its optional mask.
func parseDeclHead(s string) (Decl, error) {
	name, groups, after, err := splitReg(s)
	if err != nil {
		return Decl{}, err
	}
	file, err := fileNamed(name)
	if err != nil {
		return Decl{}, err
	}
	if file == FileImm {
		return Decl{}, errors.New("IMM is declared by an IMM line")
	}
	index, err := lastGroup(file, groups)
	if err != nil {
		return Decl{}, err
	}
	first, last, err := parseRange(index)
	if err != nil {
		return Decl{}, err
	}
	if _, err := maskSuffix(after); err != nil {
		return Decl{}, err
	}
	return Decl{File: file, First: first, Last: last}, nil
}

// parseDeclParts reads the semantic, interpolation, CENTROID, LOCAL, and ARRAY parts of a DCL line. It keeps
// no trace of CENTROID. The decoder refuses a resource with more than one sample, and with one sample the
// centroid is the center of the pixel.
func parseDeclParts(d *Decl, parts []string) error {
	centroid, local, array := false, false, false
	for _, part := range parts {
		switch {
		case part == "CENTROID":
			if d.File != FileIn {
				return errors.New("CENTROID is only for an input")
			}
			if centroid {
				return errors.New("duplicate CENTROID")
			}
			centroid = true
		case part == "LOCAL":
			if local {
				return errors.New("duplicate LOCAL")
			}
			local = true
		case strings.HasPrefix(part, "ARRAY("):
			if array {
				return errors.New("duplicate ARRAY")
			}
			array = true
			if err := validateArray(part); err != nil {
				return err
			}
		case isInterp(d.File, part):
			if d.Interp != "" {
				return errors.New("duplicate interpolation")
			}
			d.Interp = strings.Clone(part)
		default:
			name, index, err := parseSemantic(part)
			if err != nil {
				return err
			}
			if d.Semantic != "" {
				return errors.New("duplicate semantic")
			}
			d.Semantic, d.SemIndex = strings.Clone(name), index
		}
	}
	return nil
}

// isInterp reports whether part is an interpolation of a register of file.
// A bare COLOR of an input is an interpolation. A bare COLOR of an output is a semantic.
func isInterp(file File, part string) bool {
	return interpolations[part] || (part == "COLOR" && file == FileIn)
}

// validateArray validates the ARRAY(n) part of a DCL line.
func validateArray(part string) error {
	inner, ok := strings.CutPrefix(part, "ARRAY(")
	if ok {
		inner, ok = strings.CutSuffix(inner, ")")
	}
	if !ok {
		return errors.New("ARRAY needs a closing )")
	}
	_, err := parseIndex(inner)
	return err
}

// parseSemantic reads a semantic such as POSITION or GENERIC[3].
func parseSemantic(part string) (string, int, error) {
	if !strings.Contains(part, "[") {
		return validateSemantic(part, 0)
	}
	name, groups, after, err := splitReg(part)
	if err != nil {
		return "", 0, err
	}
	if after != "" {
		return "", 0, fmt.Errorf("unexpected %q after the register", after)
	}
	if len(groups) != 1 {
		return "", 0, errors.New("a semantic takes one index")
	}
	index, err := parseIndex(groups[0])
	if err != nil {
		return "", 0, err
	}
	return validateSemantic(name, index)
}

// validateSemantic accepts only the known semantic names.
func validateSemantic(name string, index int) (string, int, error) {
	if !semantics[name] {
		return "", 0, fmt.Errorf("unknown semantic or interpolation %q", name)
	}
	return name, index, nil
}

// rejectOverlap refuses a declaration that shares a register with an earlier one.
func (p *parser) rejectOverlap(d Decl) error {
	for _, e := range p.sh.Decls {
		if e.File == d.File && d.First <= e.Last && e.First <= d.Last {
			return fmt.Errorf("%s[%d..%d] overlaps %s[%d..%d]", d.File, d.First, d.Last, e.File, e.First, e.Last)
		}
	}
	return nil
}

// imm reads an IMM line. Its number must be the next one.
func (p *parser) imm(text string) error {
	name, groups, rest, err := splitReg(text)
	if err != nil {
		return err
	}
	if name != "IMM" || len(groups) != 1 {
		return errors.New("IMM needs one index")
	}
	n, err := parseIndex(groups[0])
	if err != nil {
		return err
	}
	if n != len(p.sh.Imms) {
		return fmt.Errorf("immediate %d, want %d", n, len(p.sh.Imms))
	}
	if len(p.sh.Imms) >= maxImms {
		return fmt.Errorf("more than %d immediates", maxImms)
	}
	v, err := parseImm(strings.TrimSpace(rest))
	if err != nil {
		return err
	}
	p.sh.Imms = append(p.sh.Imms, v)
	return nil
}

// parseImm reads the type and the four values of an immediate.
func parseImm(s string) ([4]float32, error) {
	var v [4]float32
	typ, body := splitWord(s)
	switch typ {
	case "FLT32", "UINT32", "INT32":
	default:
		return v, fmt.Errorf("unknown immediate type %q", typ)
	}
	items, err := braceList(body)
	if err != nil {
		return v, err
	}
	for i, item := range items {
		x, err := immValue(typ, item)
		if err != nil {
			return v, err
		}
		v[i] = x
	}
	return v, nil
}

// braceList splits "{a, b, c, d}" into its four values.
func braceList(s string) ([]string, error) {
	inner, ok := strings.CutPrefix(s, "{")
	if ok {
		inner, ok = strings.CutSuffix(inner, "}")
	}
	if !ok {
		return nil, errors.New("immediate values need braces")
	}
	items := strings.Split(inner, ",")
	if len(items) != 4 {
		return nil, fmt.Errorf("immediate needs four values, got %d", len(items))
	}
	for i, item := range items {
		items[i] = strings.Trim(item, " ")
		if items[i] == "" {
			return nil, errors.New("empty immediate value")
		}
	}
	return items, nil
}

// immValue converts one value of an immediate to its 32-bit pattern.
func immValue(typ, s string) (float32, error) {
	switch typ {
	case "FLT32":
		return floatValue(s)
	case "UINT32":
		u, err := uintValue(s)
		return math.Float32frombits(u), err
	}
	i, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a 32-bit signed number", s)
	}
	return math.Float32frombits(uint32(i)), nil
}

// floatValue reads a FLT32 value. A value with 0x is a bit pattern. Other values are decimal.
func floatValue(s string) (float32, error) {
	if strings.HasPrefix(s, "0x") {
		u, err := uintValue(s)
		return math.Float32frombits(u), err
	}
	if !isDecimalFloat(s) {
		return 0, fmt.Errorf("value %q is not a decimal number", s)
	}
	f, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a valid 32-bit float", s)
	}
	return float32(f), nil
}

// uintValue reads a decimal or hex (0x) number that fits in 32 bits.
func uintValue(s string) (uint32, error) {
	base, digits := 10, s
	if hex, ok := strings.CutPrefix(s, "0x"); ok {
		base, digits = 16, hex
	}
	u, err := strconv.ParseUint(digits, base, 32)
	if err != nil {
		return 0, fmt.Errorf("value %q is not a 32-bit unsigned number", s)
	}
	return uint32(u), nil
}

// isDecimalFloat reports whether s has only the characters of a decimal float.
func isDecimalFloat(s string) bool {
	digits := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits = true
		case strings.IndexByte("+-.eE", c) < 0:
			return false
		}
	}
	return digits
}

// inst reads an instruction line: its number, the opcode, and the operands.
func (p *parser) inst(text string) error {
	num, rest, err := splitInstNumber(text)
	if err != nil {
		return err
	}
	if num != len(p.sh.Code) {
		return fmt.Errorf("instruction number %d, want %d", num, len(p.sh.Code))
	}
	if len(p.sh.Code) >= maxInsts {
		return fmt.Errorf("more than %d instructions", maxInsts)
	}
	word, operands := splitWord(rest)
	op, sat := splitSat(word)
	if op == "END" {
		return p.end(sat, operands)
	}
	if reason, ok := refusedOps[op]; ok {
		return fmt.Errorf("opcode %s is %s, which the translation does not support", op, reason)
	}
	nsrc, ok := opSources[op]
	if !ok {
		return fmt.Errorf("unknown opcode %q", op)
	}
	if labelOps[op] {
		if operands, err = cutLabel(operands); err != nil {
			return err
		}
	}
	ops, err := splitOperands(operands)
	if err != nil {
		return err
	}
	first := 1 // the first source operand
	if noDestination[op] {
		first = 0
	}
	want := first + nsrc
	if textureOps[op] {
		want += 2 // the SAMP register and the target
	}
	if len(ops) != want {
		return fmt.Errorf("%s needs %d operands, got %d", op, want, len(ops))
	}
	in := Inst{Op: strings.Clone(op), Sat: sat}
	if first == 1 {
		if in.Dst, err = p.dst(ops[0]); err != nil {
			return err
		}
	}
	in.Src = make([]Operand, 0, nsrc)
	for _, s := range ops[first : first+nsrc] {
		o, err := p.src(s)
		if err != nil {
			return err
		}
		in.Src = append(in.Src, o)
	}
	if textureOps[op] {
		if in.Unit, in.Target, err = p.texOperands(op, ops[first+nsrc], ops[first+nsrc+1]); err != nil {
			return err
		}
	}
	if err := validateInst(in, p.sh.Vertex); err != nil {
		return err
	}
	if err := p.blocks.step(len(p.sh.Code), op); err != nil {
		return err
	}
	p.sh.Code = append(p.sh.Code, in)
	return nil
}

// texOperands reads the SAMP register and the target of a texture instruction. The SAMP register
// takes no swizzle, and it must be declared.
func (p *parser) texOperands(op, samp, target string) (int, string, error) {
	name, groups, rest, err := splitReg(samp)
	if err != nil {
		return 0, "", err
	}
	file, err := fileNamed(name)
	if err != nil {
		return 0, "", err
	}
	if file != FileSamp {
		return 0, "", fmt.Errorf("%s needs a SAMP register, not %s", op, name)
	}
	unit, err := regIndex(file, groups)
	if err != nil {
		return 0, "", err
	}
	if rest != "" {
		return 0, "", fmt.Errorf("unexpected %q after the register", rest)
	}
	if !p.known(FileSamp, unit) {
		return 0, "", fmt.Errorf("SAMP[%d] is not declared", unit)
	}
	if !textureTargets[target] {
		return 0, "", fmt.Errorf("unknown texture target %q", target)
	}
	return unit, strings.Clone(target), nil
}

// end reads the END instruction. It must be the last line, and it must close no block.
func (p *parser) end(sat bool, operands string) error {
	if sat {
		return errors.New("END takes no _SAT")
	}
	if operands != "" {
		return errors.New("END takes no operands")
	}
	if err := p.blocks.step(len(p.sh.Code), "END"); err != nil {
		return err
	}
	p.sh.Code = append(p.sh.Code, Inst{Op: "END"})
	p.ended = true
	return nil
}

// splitInstNumber splits "3: MOV ..." into the number 3 and the text after the colon.
func splitInstNumber(text string) (int, string, error) {
	digits, rest, found := strings.Cut(text, ":")
	if !found {
		return 0, "", errors.New("instruction needs a number and a colon")
	}
	if !isDigits(digits) {
		return 0, "", fmt.Errorf("instruction number %q is not a number", digits)
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0, "", fmt.Errorf("instruction number %q is too large", digits)
	}
	return n, strings.TrimLeft(rest, " "), nil
}

// splitSat removes the _SAT suffix of an opcode word.
func splitSat(word string) (string, bool) {
	if op, ok := strings.CutSuffix(word, "_SAT"); ok {
		return op, true
	}
	return word, false
}

// dst reads a destination operand, which must be OUT, TEMP, or ADDR. validateInst limits ADDR to
// UARL.
func (p *parser) dst(s string) (Dst, error) {
	name, groups, rest, err := splitReg(s)
	if err != nil {
		return Dst{}, err
	}
	file, err := fileNamed(name)
	if err != nil {
		return Dst{}, err
	}
	if file != FileOut && file != FileTemp && file != FileAddr {
		return Dst{}, fmt.Errorf("destination %s must be OUT, TEMP, or ADDR", name)
	}
	index, err := regIndex(file, groups)
	if err != nil {
		return Dst{}, err
	}
	mask, err := maskSuffix(rest)
	if err != nil {
		return Dst{}, err
	}
	if !p.known(file, index) {
		return Dst{}, fmt.Errorf("%s[%d] is not declared", file, index)
	}
	return Dst{File: file, Index: index, Mask: mask}, nil
}

// src reads a source operand with its optional sign, absolute value bars, and swizzle.
func (p *parser) src(s string) (Operand, error) {
	var o Operand
	s, o.Neg = strings.CutPrefix(s, "-")
	if strings.HasPrefix(s, "|") {
		inner, ok := strings.CutSuffix(s[1:], "|")
		if !ok {
			return Operand{}, errors.New("missing closing |")
		}
		s, o.Abs = inner, true
	}
	name, groups, rest, err := splitReg(s)
	if err != nil {
		return Operand{}, err
	}
	file, err := sourceFile(name)
	if err != nil {
		return Operand{}, err
	}
	index, err := lastGroup(file, groups)
	if err != nil {
		return Operand{}, err
	}
	o.File = file
	if strings.Contains(index, "[") {
		err = p.indirect(&o, index)
	} else {
		o.Index, err = parseIndex(index)
	}
	if err != nil {
		return Operand{}, err
	}
	if o.Swizzle, err = swizzleSuffix(rest); err != nil {
		return Operand{}, err
	}
	if !o.Indirect && !p.known(file, o.Index) {
		return Operand{}, fmt.Errorf("%s[%d] is not declared", file, o.Index)
	}
	return o, nil
}

// indirect reads the index of an indirect operand, such as ADDR[0].x+3, into o. Only CONST takes
// such an index. The ADDR register and a CONST range must be declared. The CONST register that the
// index names at run time need not be declared.
func (p *parser) indirect(o *Operand, index string) error {
	if o.File != FileConst {
		return fmt.Errorf("indirect addressing of %s is not supported", o.File)
	}
	addr, comp, offset, err := indirectIndex(index)
	if err != nil {
		return err
	}
	if !p.known(FileAddr, addr) {
		return fmt.Errorf("ADDR[%d] is not declared", addr)
	}
	if !p.declares(FileConst) {
		return errors.New("CONST is not declared for the indirect read")
	}
	o.Indirect, o.AddrIndex, o.AddrComp, o.Index = true, addr, comp, offset
	return nil
}

// indirectIndex reads the index ADDR[n].c, ADDR[n].c+k, or ADDR[n].c-k. It returns n, the component
// c, and the offset k with its sign.
func indirectIndex(s string) (int, uint8, int, error) {
	bad := fmt.Errorf("indirect index %q is not ADDR[n].c, ADDR[n].c+k, or ADDR[n].c-k", s)
	inner, ok := strings.CutPrefix(s, "ADDR[")
	if !ok {
		return 0, 0, 0, bad
	}
	digits, rest, ok := strings.Cut(inner, "]")
	if !ok || !isDigits(digits) || len(rest) < 2 || rest[0] != '.' {
		return 0, 0, 0, bad
	}
	addr, err := parseIndex(digits)
	if err != nil {
		return 0, 0, 0, err
	}
	comp, err := componentOf(rest[1])
	if err != nil {
		return 0, 0, 0, bad
	}
	rest = rest[2:]
	if rest == "" {
		return addr, comp, 0, nil
	}
	sign := 1
	switch rest[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, 0, 0, bad
	}
	if !isDigits(rest[1:]) {
		return 0, 0, 0, bad
	}
	offset, err := parseIndex(rest[1:])
	if err != nil {
		return 0, 0, 0, err
	}
	return addr, comp, sign * offset, nil
}

// declares reports whether a DCL line before this line declares a register of file.
func (p *parser) declares(file File) bool {
	for _, d := range p.sh.Decls {
		if d.File == file {
			return true
		}
	}
	return false
}

// sourceFile returns the file of a source register. OUT, SAMP, SVIEW, and ADDR are not readable here.
// An indirect operand reads ADDR in its index.
func sourceFile(name string) (File, error) {
	file, err := fileNamed(name)
	if err != nil {
		return 0, err
	}
	switch file {
	case FileOut:
		return 0, errors.New("OUT is not readable")
	case FileSamp, FileSview, FileAddr:
		return 0, fmt.Errorf("%s is not a source file", file)
	}
	return file, nil
}

// known reports whether a register of file and index is declared before this line.
func (p *parser) known(file File, index int) bool {
	if file == FileImm {
		return index < len(p.sh.Imms)
	}
	for _, d := range p.sh.Decls {
		if d.File == file && d.First <= index && index <= d.Last {
			return true
		}
	}
	return false
}

// fileNamed returns the file with the TGSI name name.
func fileNamed(name string) (File, error) {
	file, ok := fileByName[name]
	if !ok {
		return 0, fmt.Errorf("unknown register file %q", name)
	}
	return file, nil
}

// splitReg reads a register name with one or two bracketed indexes, such as
// "CONST[0][3]". It returns the name, the texts of the brackets, and the text after them.
// A bracket can hold brackets, such as "CONST[ADDR[0].x]". The callers read the text of each bracket.
func splitReg(s string) (string, []string, string, error) {
	n := 0
	for n < len(s) && s[n] >= 'A' && s[n] <= 'Z' {
		n++
	}
	name, rest := s[:n], s[n:]
	if name == "" {
		return "", nil, "", errors.New("register needs a file name")
	}
	var groups []string
	for strings.HasPrefix(rest, "[") {
		end := closingBracket(rest)
		if end < 0 {
			return "", nil, "", fmt.Errorf("register %s is missing ]", name)
		}
		groups = append(groups, rest[1:end])
		rest = rest[end+1:]
	}
	if len(groups) == 0 {
		return "", nil, "", fmt.Errorf("register %s needs an index in brackets", name)
	}
	if len(groups) > 2 {
		return "", nil, "", fmt.Errorf("register %s has more than two indexes", name)
	}
	return name, groups, rest, nil
}

// closingBracket returns the position of the ] that closes the [ at the start of s, or -1.
func closingBracket(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// lastGroup returns the index that a register names. A CONST takes a first index of 0 and a second index.
func lastGroup(file File, groups []string) (string, error) {
	switch {
	case len(groups) == 1:
		return groups[0], nil
	case file != FileConst:
		return "", fmt.Errorf("only CONST takes two indexes, not %s", file)
	}
	if first, err := parseIndex(groups[0]); err != nil || first != 0 {
		return "", errors.New("the first index of CONST must be 0")
	}
	return groups[1], nil
}

// regIndex returns the index of a register that takes one index.
func regIndex(file File, groups []string) (int, error) {
	s, err := lastGroup(file, groups)
	if err != nil {
		return 0, err
	}
	return parseIndex(s)
}

// parseIndex reads an index from 0 to maxIndex.
func parseIndex(s string) (int, error) {
	if !isDigits(s) {
		return 0, fmt.Errorf("index %q is not a number", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n > maxIndex {
		return 0, fmt.Errorf("index %s is above %d", s, maxIndex)
	}
	return n, nil
}

// parseRange reads "n" or "first..last". It returns an error when first is above last.
func parseRange(s string) (int, int, error) {
	a, b, isRange := strings.Cut(s, "..")
	if !isRange {
		n, err := parseIndex(s)
		return n, n, err
	}
	first, err := parseIndex(a)
	if err != nil {
		return 0, 0, err
	}
	last, err := parseIndex(b)
	if err != nil {
		return 0, 0, err
	}
	if first > last {
		return 0, 0, fmt.Errorf("range %d..%d is empty", first, last)
	}
	return first, last, nil
}

// swizzleSuffix reads the swizzle after a source register. One letter repeats four times.
func swizzleSuffix(rest string) ([4]uint8, error) {
	if rest == "" {
		return identity, nil
	}
	letters, ok := strings.CutPrefix(rest, ".")
	if !ok {
		return identity, fmt.Errorf("unexpected %q after the register", rest)
	}
	switch len(letters) {
	case 1:
		c, err := componentOf(letters[0])
		if err != nil {
			return identity, err
		}
		return [4]uint8{c, c, c, c}, nil
	case 4:
		var sw [4]uint8
		for i := range sw {
			c, err := componentOf(letters[i])
			if err != nil {
				return identity, err
			}
			sw[i] = c
		}
		return sw, nil
	}
	return identity, fmt.Errorf("swizzle %q has %d letters, want 1 or 4", letters, len(letters))
}

// maskSuffix reads the write mask after a destination or a declaration.
// The letters must be an ordered subset of xyzw. No mask means all four components.
func maskSuffix(rest string) (uint8, error) {
	if rest == "" {
		return fullMask, nil
	}
	letters, ok := strings.CutPrefix(rest, ".")
	if !ok {
		return 0, fmt.Errorf("unexpected %q after the register", rest)
	}
	if letters == "" {
		return 0, errors.New("empty write mask")
	}
	var mask uint8
	last := -1
	for i := 0; i < len(letters); i++ {
		c, err := componentOf(letters[i])
		if err != nil {
			return 0, err
		}
		if int(c) <= last {
			return 0, fmt.Errorf("mask %q is not in xyzw order", letters)
		}
		last = int(c)
		mask |= 1 << c
	}
	return mask, nil
}

// componentOf returns the number of the component x, y, z, or w.
func componentOf(c byte) (uint8, error) {
	i := strings.IndexByte("xyzw", c)
	if i < 0 {
		return 0, fmt.Errorf("component %q is not x, y, z or w", c)
	}
	return uint8(i), nil
}

// splitOperands splits the operands of a line at the commas. It removes the blanks at both ends.
func splitOperands(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	for i, part := range parts {
		parts[i] = strings.Trim(part, " ")
		if parts[i] == "" {
			return nil, errors.New("empty operand")
		}
	}
	return parts, nil
}

// splitWord splits a line at its first blank. It removes the blanks after the first word.
func splitWord(s string) (string, string) {
	word, rest, _ := strings.Cut(s, " ")
	return word, strings.TrimLeft(rest, " ")
}

// isDigits reports whether s is a non-empty string of decimal digits.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
