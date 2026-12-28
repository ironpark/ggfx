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
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/gogpu/naga/backend"
	"github.com/gogpu/naga/ir"
	"github.com/gogpu/naga/spirv"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Numbers of the SPIR-V specification that the tests read in a module.
const (
	spvVersion16 = 0x00010600 // version word of SPIR-V 1.6

	spvOpName                      = 5
	spvOpExtInst                   = 12
	spvOpDecorate                  = 71
	spvOpLogicalNot                = 168
	spvOpINotEqual                 = 171
	spvOpFOrdEqual                 = 180
	spvOpFUnordEqual               = 181
	spvOpFOrdNotEqual              = 182
	spvOpFUnordNotEqual            = 183
	spvOpKill                      = 252
	spvOpTerminateInvocation       = 4416
	spvOpDemoteToHelperInvocation  = 5380
	spvCapabilityShader            = 1
	spvCapabilityDemoteToHelper    = 5379
	spvModeOriginUpperLeft         = 7
	spvDecorationBuiltIn           = 11
	spvDecorationBinding           = 33
	spvDecorationDescriptorSet     = 34
	spvBuiltInPosition             = 0
	spvBuiltInPointSize            = 1
	spvGLSLRound, spvGLSLRoundEven = 1, 2 // instructions of GLSL.std.450
)

// spvInst is one instruction of a SPIR-V module.
type spvInst struct {
	op   uint32
	args []uint32 // the words after the first word
	at   int      // index of the first word in the module
}

// spvModule is a parsed SPIR-V module.
type spvModule struct {
	version, bound uint32
	insts          []spvInst
}

// parseSPIRV reads the header and each instruction of a module. It fails the test for a module that is not
// whole words, that lacks the magic number or the schema 0, or whose instruction passes the end.
func parseSPIRV(t *testing.T, module string) spvModule {
	t.Helper()
	if len(module) < 20 || len(module)%4 != 0 {
		t.Fatalf("the module has %d bytes, want at least 20 and whole words", len(module))
	}
	words := make([]uint32, len(module)/4)
	for i := range words {
		words[i] = binary.LittleEndian.Uint32([]byte(module[4*i:]))
	}
	if words[0] != 0x07230203 {
		t.Fatalf("magic number %#08x, want 0x07230203", words[0])
	}
	if words[3] == 0 || words[4] != 0 {
		t.Fatalf("bound %d and schema %d, want a bound above 0 and the schema 0", words[3], words[4])
	}
	m := spvModule{version: words[1], bound: words[3]}
	for i := 5; i < len(words); {
		n := int(words[i] >> 16)
		if n == 0 || i+n > len(words) {
			t.Fatalf("the instruction at the word %d has %d words, and the module has %d", i, n, len(words))
		}
		m.insts = append(m.insts, spvInst{op: words[i] & 0xffff, args: words[i+1 : i+n], at: i})
		i += n
	}
	return m
}

// count returns the number of instructions of m with the opcode op.
func (m spvModule) count(op uint32) int {
	n := 0
	for _, in := range m.insts {
		if in.op == op {
			n++
		}
	}
	return n
}

// capabilities returns the capability numbers of m in their order.
func (m spvModule) capabilities() []uint32 {
	var out []uint32
	for _, in := range m.insts {
		if in.op == spvOpCapability {
			out = append(out, in.args[0])
		}
	}
	return out
}

// spvEntry is an OpEntryPoint of a module.
type spvEntry struct {
	model, id uint32
	name      string
	iface     []uint32
}

// entries returns the entry points of m.
func (m spvModule) entries() []spvEntry {
	var out []spvEntry
	for _, in := range m.insts {
		if in.op != spvOpEntryPoint {
			continue
		}
		raw := make([]byte, 0, 4*len(in.args))
		for _, w := range in.args[2:] {
			raw = binary.LittleEndian.AppendUint32(raw, w)
		}
		name, _, _ := bytes.Cut(raw, []byte{0})
		out = append(out, spvEntry{model: in.args[0], id: in.args[1], name: string(name), iface: in.args[2+len(name)/4+1:]})
	}
	return out
}

// modes returns the operands of each OpExecutionMode of the entry point id, the mode first.
func (m spvModule) modes(id uint32) [][]uint32 {
	var out [][]uint32
	for _, in := range m.insts {
		if in.op == spvOpExecutionMode && in.args[0] == id {
			out = append(out, in.args[1:])
		}
	}
	return out
}

// decorations returns the operands of the decoration of each id that has it.
func (m spvModule) decorations(decoration uint32) map[uint32][]uint32 {
	out := map[uint32][]uint32{}
	for _, in := range m.insts {
		if in.op == spvOpDecorate && in.args[1] == decoration {
			out[in.args[0]] = in.args[2:]
		}
	}
	return out
}

// bindings returns the descriptor set and the binding of each resource of m, sorted.
func (m spvModule) bindings() [][2]uint32 {
	sets, binds := m.decorations(spvDecorationDescriptorSet), m.decorations(spvDecorationBinding)
	var out [][2]uint32
	for id, set := range sets {
		out = append(out, [2]uint32{set[0], binds[id][0]})
	}
	slices.SortFunc(out, func(a, b [2]uint32) int { return int(a[0])*1000 + int(a[1]) - int(b[0])*1000 - int(b[1]) })
	return out
}

// spvSection returns the place of an opcode in the order of the sections of a module, as the logical layout
// of the SPIR-V specification gives it.
func spvSection(op uint32) int {
	switch op {
	case spvOpCapability:
		return 0
	case spvOpExtension:
		return 1
	case spvOpExtInstImport:
		return 2
	case spvOpMemoryModel:
		return 3
	case spvOpEntryPoint:
		return 4
	case spvOpExecutionMode, spvOpExecutionModeID:
		return 5
	case 2, 3, 4, 7: // OpSourceContinued, OpSource, OpSourceExtension, OpString
		return 6
	case spvOpName, 6: // OpMemberName
		return 7
	case 330: // OpModuleProcessed
		return 8
	case spvOpDecorate, 72, 73, 74, 75, 332, 5632, 5633: // the annotation instructions
		return 9
	}
	return 10
}

// requireSPIRV fails the test unless module is a SPIR-V 1.6 module with one memory model, the sections in
// their order, and one entry point of the model with the name. The entry point has the execution mode
// SignedZeroInfNanPreserve of 32 bits once, at the end of the section of the execution modes, and the
// module declares the capability of that name once. It returns the parsed module and the entry point.
func requireSPIRV(t *testing.T, what, module string, model uint32, name string) (spvModule, spvEntry) {
	t.Helper()
	m := parseSPIRV(t, module)
	if m.version != spvVersion16 {
		t.Errorf("%s: version word %#08x, want SPIR-V 1.6", what, m.version)
	}
	if n := m.count(spvOpMemoryModel); n != 1 {
		t.Errorf("%s: %d memory models, want 1", what, n)
	}
	section, lastMode := 0, -1
	for i, in := range m.insts {
		s := spvSection(in.op)
		if s < section {
			t.Fatalf("%s: the instruction %d at the word %d is in the section %d after the section %d", what, in.op, in.at, s, section)
		}
		section = s
		if s == 5 {
			lastMode = i
		}
	}
	entries := m.entries()
	if len(entries) != 1 || entries[0].model != model || entries[0].name != name {
		t.Fatalf("%s: entry points %+v, want one of the model %d with the name %s", what, entries, model, name)
	}
	e := entries[0]
	if e.id == 0 || e.id >= m.bound {
		t.Errorf("%s: the id %d of the entry point is outside 1 to the bound %d", what, e.id, m.bound)
	}
	caps := m.capabilities()
	if n := countOf(caps, spvCapabilitySignedZeroInfNanPreserve); n != 1 || countOf(caps, spvCapabilityShader) != 1 {
		t.Errorf("%s: capabilities %v, want Shader and SignedZeroInfNanPreserve once", what, caps)
	}
	preserve := 0
	for _, mode := range m.modes(e.id) {
		if mode[0] == spvModeSignedZeroInfNanPreserve {
			preserve++
			if len(mode) != 2 || mode[1] != 32 {
				t.Errorf("%s: the mode SignedZeroInfNanPreserve has the operands %v, want 32", what, mode[1:])
			}
		}
	}
	if preserve != 1 {
		t.Errorf("%s: %d execution modes SignedZeroInfNanPreserve of the entry point %d, want 1", what, preserve, e.id)
	}
	if lastMode < 0 || !slices.Equal(m.insts[lastMode].args, []uint32{e.id, spvModeSignedZeroInfNanPreserve, 32}) {
		t.Errorf("%s: the section of the execution modes does not end with SignedZeroInfNanPreserve", what)
	}
	return m, e
}

// countOf returns the number of elements of list that equal v.
func countOf(list []uint32, v uint32) int {
	n := 0
	for _, x := range list {
		if x == v {
			n++
		}
	}
	return n
}

// spirvPair translates the two shader texts to SPIR-V and fails the test on an error. It verifies the
// layout of both modules.
func spirvPair(t *testing.T, vs, fs string, inputs []tgsi.InputType) (shaderPair, spvModule, spvModule) {
	t.Helper()
	pair, err := translatePairFor(gpu3d.ShaderSPIRV, mustParseShader(t, vs), mustParseShader(t, fs), inputs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	vm, _ := requireSPIRV(t, "vertex module", pair.vertexSource, spvExecutionModelVertex, "vs_main")
	fm, _ := requireSPIRV(t, "fragment module", pair.fragmentSource, spvExecutionModelFragment, "fs_main")
	return pair, vm, fm
}

// TestShaderSPIRVRecorded translates the recorded pairs to SPIR-V 1.6. Each module has the layout of
// requireSPIRV, and the names and the constant counts equal the ones of HLSL.
func TestShaderSPIRVRecorded(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"triangle", triVS, triFS}, {"clear", clearVS, clearFS}} {
		pair, err := translatePairFor(gpu3d.ShaderSPIRV, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		hlsl, err := translatePairFor(gpu3d.ShaderHLSL, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, ve := requireSPIRV(t, c.name+" vertex", pair.vertexSource, spvExecutionModelVertex, "vs_main")
		fm, fe := requireSPIRV(t, c.name+" fragment", pair.fragmentSource, spvExecutionModelFragment, "fs_main")
		if modes := fm.modes(fe.id); len(modes) != 2 || modes[0][0] != spvModeOriginUpperLeft {
			t.Errorf("%s: fragment execution modes %v, want OriginUpperLeft and then SignedZeroInfNanPreserve", c.name, modes)
		}
		if len(ve.iface) == 0 || len(fe.iface) == 0 {
			t.Errorf("%s: an entry point has no interface: %v and %v", c.name, ve.iface, fe.iface)
		}
		if pair.vertexEntry != "vs_main" || pair.fragmentEntry != "fs_main" {
			t.Errorf("%s: entries %q and %q, want vs_main and fs_main", c.name, pair.vertexEntry, pair.fragmentEntry)
		}
		if pair.vertexConstants != hlsl.vertexConstants || pair.fragmentConstants != hlsl.fragmentConstants {
			t.Errorf("%s: constants %d and %d, HLSL has %d and %d", c.name,
				pair.vertexConstants, pair.fragmentConstants, hlsl.vertexConstants, hlsl.fragmentConstants)
		}
		desc := gpu3d.PipelineDesc{VertexSource: pair.vertexSource, FragmentSource: pair.fragmentSource,
			VertexEntry: pair.vertexEntry, FragmentEntry: pair.fragmentEntry}
		if err := desc.Validate(); err != nil {
			t.Errorf("%s: descriptor: %v", c.name, err)
		}
		for _, s := range []string{pair.vertexSource, pair.fragmentSource} {
			if !gpu3d.IsSPIRV(s) || len(s) > maxSPIRVBytes {
				t.Errorf("%s: a source of %d bytes is no SPIR-V module inside the limit %d", c.name, len(s), maxSPIRVBytes)
			}
		}
	}
	if got := languageName(gpu3d.ShaderSPIRV); got != "SPIR-V" {
		t.Errorf("languageName(ShaderSPIRV) = %q, want SPIR-V", got)
	}
	if got, want := maxSPIRVBytes, 1<<20; got != want {
		t.Errorf("maxSPIRVBytes %d, want %d", got, want)
	}
	if got, want := gpu3d.MaxSPIRVBytes, maxSPIRVBytes; got != want {
		t.Errorf("gpu3d.MaxSPIRVBytes %d, want the limit %d of the decoder", got, want)
	}
}

// spvWords returns the bytes of the instruction with the opcode and the operand words.
func spvWords(op uint32, args ...uint32) []byte {
	out := binary.LittleEndian.AppendUint32(nil, uint32(1+len(args))<<16|op)
	for _, a := range args {
		out = binary.LittleEndian.AppendUint32(out, a)
	}
	return out
}

// spvString returns the words of a literal string: its bytes, a zero byte, and zero bytes up to a whole word.
func spvString(s string) []uint32 {
	b := append([]byte(s), 0)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	out := make([]uint32, len(b)/4)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(b[4*i:])
	}
	return out
}

// spvEntryPoint returns the bytes of an OpEntryPoint of the model, the function id, the name, and one
// interface id.
func spvEntryPoint(model, id uint32, name string) []byte {
	return spvWords(spvOpEntryPoint, append(append([]uint32{model, id}, spvString(name)...), 99)...)
}

// spvHeaderBytes is the header of a module of SPIR-V 1.6 with the bound 100.
var spvHeaderBytes = slices.Concat(
	binary.LittleEndian.AppendUint32(nil, 0x07230203),
	binary.LittleEndian.AppendUint32(nil, spvVersion16),
	binary.LittleEndian.AppendUint32(nil, 0),
	binary.LittleEndian.AppendUint32(nil, 100),
	binary.LittleEndian.AppendUint32(nil, 0))

// TestPreserveNaN verifies the place and the words of the execution mode that preserveNaN adds, on modules
// that the test builds. The instruction goes after the last entry point and the last execution mode, and
// before the first instruction of a later section. It names the function of the entry point of the stage
// and the name. The input is not changed, and a module that has the instruction keeps its bytes.
func TestPreserveNaN(t *testing.T) {
	shader := spvWords(spvOpCapability, spvCapabilityShader)
	preserve := spvWords(spvOpCapability, spvCapabilitySignedZeroInfNanPreserve)
	ext := spvWords(spvOpExtension, spvString("SPV_KHR_float_controls")...)
	imp := spvWords(spvOpExtInstImport, append([]uint32{1}, spvString("GLSL.std.450")...)...)
	mem := spvWords(spvOpMemoryModel, 0, 1)
	vsEntry := spvEntryPoint(spvExecutionModelVertex, 31, "vs_main")
	fsEntry := spvEntryPoint(spvExecutionModelFragment, 86, "fs_main")
	origin := spvWords(spvOpExecutionMode, 86, spvModeOriginUpperLeft)
	name := spvWords(spvOpName, append([]uint32{31}, spvString("vs_main")...)...)
	decorate := spvWords(spvOpDecorate, 17, spvDecorationBinding, 0)
	void := spvWords(19, 2) // OpTypeVoid
	mode := func(id uint32) []byte {
		return spvWords(spvOpExecutionMode, id, spvModeSignedZeroInfNanPreserve, 32)
	}
	if got, want := mode(31), []byte{16, 0, 4, 0, 31, 0, 0, 0, 0x6d, 0x11, 0, 0, 32, 0, 0, 0}; !bytes.Equal(got, want) {
		t.Fatalf("the instruction is % x, want % x", got, want)
	}

	cases := []struct {
		name   string
		before [][]byte // the module up to the place of the new instruction
		after  [][]byte // the rest of the module
		stage  ir.ShaderStage
		entry  string
		id     uint32
	}{
		{"vertex before the annotations", [][]byte{shader, preserve, imp, mem, vsEntry}, [][]byte{decorate, void}, ir.StageVertex, "vs_main", 31},
		{"fragment after its origin", [][]byte{shader, preserve, imp, mem, fsEntry, origin}, [][]byte{decorate, void}, ir.StageFragment, "fs_main", 86},
		{"before the debug names", [][]byte{shader, preserve, mem, vsEntry}, [][]byte{name, decorate, void}, ir.StageVertex, "vs_main", 31},
		{"before the types", [][]byte{preserve, shader, mem, vsEntry}, [][]byte{void}, ir.StageVertex, "vs_main", 31},
		{"with an extension", [][]byte{shader, preserve, ext, imp, mem, vsEntry}, [][]byte{void}, ir.StageVertex, "vs_main", 31},
		{"two entry points, the first", [][]byte{shader, preserve, mem, vsEntry, fsEntry, origin}, [][]byte{void}, ir.StageVertex, "vs_main", 31},
		{"two entry points, the second", [][]byte{shader, preserve, mem, vsEntry, fsEntry, origin}, [][]byte{void}, ir.StageFragment, "fs_main", 86},
		{"the mode of another entry point", [][]byte{shader, preserve, mem, vsEntry, fsEntry, origin, mode(86)}, [][]byte{void}, ir.StageVertex, "vs_main", 31},
		{"a name that starts with the name of another", [][]byte{shader, preserve, mem, spvEntryPoint(spvExecutionModelVertex, 7, "vs_main2"), vsEntry},
			[][]byte{void}, ir.StageVertex, "vs_main", 31},
		{"a name of whole words", [][]byte{shader, preserve, mem, spvEntryPoint(spvExecutionModelVertex, 44, "vs_main_"), vsEntry},
			[][]byte{void}, ir.StageVertex, "vs_main_", 44},
		{"the same name in two stages", [][]byte{shader, preserve, mem, spvEntryPoint(spvExecutionModelFragment, 9, "vs_main"), vsEntry},
			[][]byte{void}, ir.StageVertex, "vs_main", 31},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := slices.Concat(append([][]byte{spvHeaderBytes}, c.before...)...)
			after := slices.Concat(c.after...)
			in := slices.Concat(before, after)
			saved := slices.Clone(in)
			got, err := preserveNaN(in, c.stage, c.entry)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(in, saved) {
				t.Error("preserveNaN changed its input")
			}
			if want := slices.Concat(before, mode(c.id), after); !bytes.Equal(got, want) {
				t.Fatalf("module\n% x\nwant\n% x", got, want)
			}
			// The result has the instruction, so a second call adds nothing and returns a new slice.
			again, err := preserveNaN(got, c.stage, c.entry)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(again, got) {
				t.Errorf("a second call changes the module\n% x\nwant\n% x", again, got)
			}
			if &again[0] == &got[0] {
				t.Error("a second call returns its input")
			}
			m := parseSPIRV(t, string(got))
			if n := len(m.modes(c.id)); n == 0 {
				t.Errorf("the entry point %d has no execution mode", c.id)
			}
		})
	}
}

// TestPreserveNaNRefusals verifies that preserveNaN returns errSPIRVLayout, and no module, for each input
// that it cannot change into a valid module. No input makes it panic.
func TestPreserveNaNRefusals(t *testing.T) {
	shader := spvWords(spvOpCapability, spvCapabilityShader)
	preserve := spvWords(spvOpCapability, spvCapabilitySignedZeroInfNanPreserve)
	mem := spvWords(spvOpMemoryModel, 0, 1)
	entry := spvEntryPoint(spvExecutionModelVertex, 31, "vs_main")
	void := spvWords(19, 2)
	module := func(parts ...[]byte) []byte {
		return slices.Concat(append([][]byte{spvHeaderBytes}, parts...)...)
	}
	good := module(shader, preserve, mem, entry, void)
	if _, err := preserveNaN(good, ir.StageVertex, "vs_main"); err != nil {
		t.Fatalf("the base module: %v", err)
	}
	bigEndian := slices.Clone(good)
	copy(bigEndian, []byte{0x07, 0x23, 0x02, 0x03})
	zeroCount := module(shader, preserve, mem, entry, []byte{19, 0, 0, 0}, void)
	longCount := module(shader, preserve, mem, entry, []byte{19, 0, 9, 0}, []byte{2, 0, 0, 0})
	shortEntry := module(shader, preserve, mem, spvWords(spvOpEntryPoint, spvExecutionModelVertex, 31), void)
	cases := []struct {
		name   string
		module []byte
		stage  ir.ShaderStage
		entry  string
	}{
		{"nil", nil, ir.StageVertex, "vs_main"},
		{"only the magic number", good[:4], ir.StageVertex, "vs_main"},
		{"four words", good[:16], ir.StageVertex, "vs_main"},
		{"only the header", good[:20], ir.StageVertex, "vs_main"},
		{"a byte more than whole words", append(slices.Clone(good), 0), ir.StageVertex, "vs_main"},
		{"the magic number in big-endian order", bigEndian, ir.StageVertex, "vs_main"},
		{"no capability", module(shader, mem, entry, void), ir.StageVertex, "vs_main"},
		{"no entry point", module(shader, preserve, mem, void), ir.StageVertex, "vs_main"},
		{"another name", good, ir.StageVertex, "vs_other"},
		{"a longer name", good, ir.StageVertex, "vs_main2"},
		{"a shorter name", good, ir.StageVertex, "vs_mai"},
		{"the empty name", good, ir.StageVertex, ""},
		{"another stage", good, ir.StageFragment, "vs_main"},
		{"no instruction after the execution modes", module(shader, preserve, mem, entry), ir.StageVertex, "vs_main"},
		{"an instruction of zero words", zeroCount, ir.StageVertex, "vs_main"},
		{"an instruction past the end", longCount, ir.StageVertex, "vs_main"},
		{"an entry point without a name", shortEntry, ir.StageVertex, "vs_main"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := preserveNaN(c.module, c.stage, c.entry)
			if !errors.Is(err, errSPIRVLayout) || got != nil {
				t.Fatalf("got %d bytes and the error %v, want only errSPIRVLayout", len(got), err)
			}
		})
	}

	// Each cut of a module of naga, and each cut with other bytes at its end, gives a module or the error.
	pair, _, _ := spirvPair(t, drawVS, drawFS, nil)
	real := []byte(pair.fragmentSource)
	for n := 0; n <= len(real); n++ {
		for _, tail := range [][]byte{nil, {0xff, 0xff, 0xff, 0xff}, {0, 0, 0, 0}, {15, 0, 1, 0}} {
			in := append(slices.Clone(real[:n]), tail...)
			out, err := preserveNaN(in, ir.StageFragment, "fs_main")
			if (err == nil) == (out == nil) || (err != nil && !errors.Is(err, errSPIRVLayout)) {
				t.Fatalf("%d bytes and the tail % x: %d bytes and the error %v", n, tail, len(out), err)
			}
			if err == nil && len(out) != len(in) && len(out) != len(in)+16 {
				t.Fatalf("%d bytes and the tail % x: the result has %d bytes", n, tail, len(out))
			}
		}
	}
	if errSPIRVLayout.Error() != "the SPIR-V module has no layout that the decoder can read" {
		t.Errorf("errSPIRVLayout is %q", errSPIRVLayout)
	}
}

// TestShaderSPIRVPreserveNaN verifies that each module of a translated pair has the capability and the
// execution mode once, and that the vertex module, which has no other mode, has only this one. The
// translator adds the mode: the module of naga has none, and the capability comes from the options.
func TestShaderSPIRVPreserveNaN(t *testing.T) {
	var raw [][]byte
	saved := spirvCompile
	t.Cleanup(func() { spirvCompile = saved })
	spirvCompile = func(m *ir.Module, o spirv.Options) ([]byte, spirv.TranslationInfo, error) {
		b, info, err := saved(m, o)
		raw = append(raw, slices.Clone(b))
		return b, info, err
	}
	pair, vm, fm := spirvPair(t, drawVS, unitFS(0, true), nil)
	if len(raw) != 2 {
		t.Fatalf("%d calls of spirv.Compile, want 2", len(raw))
	}
	for i, s := range []struct {
		what   string
		module string
		parsed spvModule
		modes  int
	}{{"vertex", pair.vertexSource, vm, 1}, {"fragment", pair.fragmentSource, fm, 2}} {
		if len(s.module) != len(raw[i])+16 {
			t.Errorf("%s: the module has %d bytes, and the module of naga has %d: want 16 more", s.what, len(s.module), len(raw[i]))
		}
		naga := parseSPIRV(t, string(raw[i]))
		if n := countOf(naga.capabilities(), spvCapabilitySignedZeroInfNanPreserve); n != 1 {
			t.Errorf("%s: the module of naga declares the capability %d times, want 1", s.what, n)
		}
		e := s.parsed.entries()[0]
		if n := len(naga.modes(e.id)); n != s.modes-1 {
			t.Errorf("%s: the module of naga has %d execution modes, want %d", s.what, n, s.modes-1)
		}
		if n := len(s.parsed.modes(e.id)); n != s.modes {
			t.Errorf("%s: %d execution modes, want %d", s.what, n, s.modes)
		}
		// Without the new instruction, the module is the module of naga.
		var rest []byte
		for _, in := range s.parsed.insts {
			if in.op == spvOpExecutionMode && in.args[1] == spvModeSignedZeroInfNanPreserve {
				rest = slices.Concat([]byte(s.module[:4*in.at]), []byte(s.module[4*in.at+16:]))
			}
		}
		if !bytes.Equal(rest, raw[i]) {
			t.Errorf("%s: the module differs from the module of naga in more than the new instruction", s.what)
		}
	}

	// A module of naga without the capability is refused, and so is one that is no module.
	for _, c := range []struct {
		name   string
		module func(b []byte) []byte
	}{
		{"no capability", func(b []byte) []byte {
			m := parseSPIRV(t, string(b))
			for _, in := range m.insts {
				if in.op == spvOpCapability && in.args[0] == spvCapabilitySignedZeroInfNanPreserve {
					return slices.Concat(b[:4*in.at], b[4*in.at+8:])
				}
			}
			return b
		}},
		{"no module", func([]byte) []byte { return []byte("not a module of SPIR-V at all") }},
		{"empty", func([]byte) []byte { return nil }},
	} {
		spirvCompile = func(m *ir.Module, o spirv.Options) ([]byte, spirv.TranslationInfo, error) {
			b, info, err := saved(m, o)
			return c.module(b), info, err
		}
		text, name, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
		if !errors.Is(err, errSPIRVLayout) || text != "" || name != "" {
			t.Errorf("%s: %d bytes, the name %q, and the error %v, want only errSPIRVLayout", c.name, len(text), name, err)
		}
		if err != nil && err.Error() != "virgl: shader: the SPIR-V module has no layout that the decoder can read" {
			t.Errorf("%s: error %q", c.name, err)
		}
	}
}

// TestShaderSPIRVBindings verifies the descriptor set and the binding of each resource. The vertex stage has
// the set 0 and the fragment stage has the set 1. In its set, the constants are the binding 0, and the
// texture and the sampler of the sampler unit u are the bindings 1 + 2u and 2 + 2u.
func TestShaderSPIRVBindings(t *testing.T) {
	for stage, set := range map[ir.ShaderStage]uint32{ir.StageVertex: 0, ir.StageFragment: 1} {
		m := spirvBindings(stage)
		if m == nil || len(m) != 1+2*tgsi.MaxSamplerUnits {
			t.Fatalf("stage %d: %d bindings, want %d", stage, len(m), 1+2*tgsi.MaxSamplerUnits)
		}
		want := map[ir.ResourceBinding]spirv.BindingInfo{{Group: 0, Binding: 0}: {DescriptorSet: set, Binding: 0}}
		for u := range tgsi.MaxSamplerUnits {
			want[ir.ResourceBinding{Group: 0, Binding: uint32(1 + 2*u)}] = spirv.BindingInfo{DescriptorSet: set, Binding: uint32(1 + 2*u)}
			want[ir.ResourceBinding{Group: 0, Binding: uint32(2 + 2*u)}] = spirv.BindingInfo{DescriptorSet: set, Binding: uint32(2 + 2*u)}
		}
		if !reflect.DeepEqual(m, want) {
			t.Errorf("stage %d: bindings %v, want %v", stage, m, want)
		}
	}
	if spirvVertexSet != 0 || spirvFragmentSet != 1 {
		t.Errorf("sets %d and %d, want 0 and 1", spirvVertexSet, spirvFragmentSet)
	}

	for u := range tgsi.MaxSamplerUnits {
		_, vm, fm := spirvPair(t, unitVS(u), unitFS(u, true), nil)
		tex, samp := uint32(1+2*u), uint32(2+2*u)
		if got, want := vm.bindings(), [][2]uint32{{0, 0}, {0, tex}, {0, samp}}; !slices.Equal(got, want) {
			t.Errorf("unit %d: vertex bindings %v, want %v", u, got, want)
		}
		if got, want := fm.bindings(), [][2]uint32{{1, 0}, {1, tex}, {1, samp}}; !slices.Equal(got, want) {
			t.Errorf("unit %d: fragment bindings %v, want %v", u, got, want)
		}
	}

	// A fragment shader without constants and without a sampler has no resource. The vertex shader has its
	// constants, which hold the sys vector.
	_, vm, fm := spirvPair(t, drawVS, drawFS, nil)
	if got, want := vm.bindings(), [][2]uint32{{0, 0}}; !slices.Equal(got, want) {
		t.Errorf("plain vertex bindings %v, want %v", got, want)
	}
	if got := fm.bindings(); len(got) != 0 {
		t.Errorf("plain fragment bindings %v, want none", got)
	}

	// Two units of one shader keep their own bindings.
	two := shaderText([]string{
		"FRAG", "DCL IN[0].xy, GENERIC[0], PERSPECTIVE", "DCL OUT[0], COLOR",
		"DCL SAMP[2]", "DCL SVIEW[2], 2D, FLOAT", "DCL SAMP[9]", "DCL SVIEW[9], 2D, FLOAT", "DCL TEMP[0..1]",
	}, []string{
		"TEX TEMP[0], IN[0].xyyy, SAMP[2], 2D",
		"TEX TEMP[1], IN[0].xyyy, SAMP[9], 2D",
		"ADD OUT[0], TEMP[0], TEMP[1]",
	}, "")
	_, _, fm = spirvPair(t, drawVS, two, nil)
	if got, want := fm.bindings(), [][2]uint32{{1, 5}, {1, 6}, {1, 19}, {1, 20}}; !slices.Equal(got, want) {
		t.Errorf("fragment bindings of two units %v, want %v", got, want)
	}
}

// TestShaderSPIRVOptions verifies each option that translateNagaSPIRV gives to naga, for both stages.
func TestShaderSPIRVOptions(t *testing.T) {
	var got []spirv.Options
	saved := spirvCompile
	t.Cleanup(func() { spirvCompile = saved })
	spirvCompile = func(m *ir.Module, o spirv.Options) ([]byte, spirv.TranslationInfo, error) {
		got = append(got, o)
		return saved(m, o)
	}
	spirvPair(t, drawVS, drawFS, nil)
	if len(got) != 2 {
		t.Fatalf("%d calls of spirv.Compile, want 2", len(got))
	}
	policies := backend.BoundsCheckPolicies{
		Index:        backend.BoundsCheckReadZeroSkipWrite,
		Buffer:       backend.BoundsCheckReadZeroSkipWrite,
		ImageLoad:    backend.BoundsCheckReadZeroSkipWrite,
		BindingArray: backend.BoundsCheckReadZeroSkipWrite,
	}
	for i, want := range []backend.EntryPointSelector{
		{Stage: ir.StageVertex, Name: "vs_main"},
		{Stage: ir.StageFragment, Name: "fs_main"},
	} {
		o := got[i]
		if o.Version != (spirv.Version{Major: 1, Minor: 6}) {
			t.Errorf("%s: Version %v, want 1.6", want.Name, o.Version)
		}
		if !slices.Equal(o.ExtraCapabilities, []spirv.Capability{4466}) {
			t.Errorf("%s: ExtraCapabilities %v, want SignedZeroInfNanPreserve (4466)", want.Name, o.ExtraCapabilities)
		}
		if !o.ForcePointSize || !o.DemoteToHelperInvocation {
			t.Errorf("%s: ForcePointSize %t and DemoteToHelperInvocation %t, want both true", want.Name, o.ForcePointSize, o.DemoteToHelperInvocation)
		}
		if o.AdjustCoordinateSpace || o.FakeMissingBindings || o.SkipLoopBounding || o.SkipIntDivChecks {
			t.Errorf("%s: AdjustCoordinateSpace %t, FakeMissingBindings %t, SkipLoopBounding %t, SkipIntDivChecks %t, want all false",
				want.Name, o.AdjustCoordinateSpace, o.FakeMissingBindings, o.SkipLoopBounding, o.SkipIntDivChecks)
		}
		if o.BoundsCheckPolicies != policies {
			t.Errorf("%s: BoundsCheckPolicies %+v, want read zero and skip write for each", want.Name, o.BoundsCheckPolicies)
		}
		if o.EntryPoint == nil || *o.EntryPoint != want {
			t.Errorf("%s: EntryPoint %+v, want %+v", want.Name, o.EntryPoint, want)
		}
		if o.BindingMap == nil || !reflect.DeepEqual(o.BindingMap, spirvBindings(want.Stage)) {
			t.Errorf("%s: BindingMap differs from spirvBindings", want.Name)
		}
		if o.Debug || o.UseStorageInputOutput16 || o.SkipRayQueryInitTracking || o.AllowedCapabilities != nil || o.ClampFragDepth != nil ||
			o.ZeroInitializeWorkgroupMemory != backend.ZeroInitWorkgroupPolyfill {
			t.Errorf("%s: an option that the decoder does not use is set: %+v", want.Name, o)
		}
	}
}

// TestShaderSPIRVPointSize verifies that the vertex module writes the built-in point size, which Vulkan needs
// to draw points, and that its position stays a built-in. The fragment module has no such output.
func TestShaderSPIRVPointSize(t *testing.T) {
	_, vm, fm := spirvPair(t, drawVS, drawFS, nil)
	builtins := map[uint32]int{}
	var size uint32
	for id, b := range vm.decorations(spvDecorationBuiltIn) {
		builtins[b[0]]++
		if b[0] == spvBuiltInPointSize {
			size = id
		}
	}
	if builtins[spvBuiltInPointSize] != 1 || builtins[spvBuiltInPosition] != 1 {
		t.Errorf("vertex built-ins %v, want one position and one point size", builtins)
	}
	if e := vm.entries()[0]; !slices.Contains(e.iface, size) {
		t.Errorf("the interface %v of the vertex entry point lacks the point size %d", e.iface, size)
	}
	for _, b := range fm.decorations(spvDecorationBuiltIn) {
		if b[0] == spvBuiltInPointSize {
			t.Error("the fragment module has a point size")
		}
	}
}

// TestShaderSPIRVDiscard verifies that KILL_IF makes a helper invocation and does not end the invocation, so
// the derivatives of the other pixels of the quad stay defined.
func TestShaderSPIRVDiscard(t *testing.T) {
	_, _, fm := spirvPair(t, drawVS, opFS(nil, "KILL_IF TEMP[0].xxxx"), nil)
	if n := fm.count(spvOpDemoteToHelperInvocation); n != 1 {
		t.Errorf("%d OpDemoteToHelperInvocation, want 1", n)
	}
	if fm.count(spvOpKill) != 0 || fm.count(spvOpTerminateInvocation) != 0 {
		t.Error("the module ends an invocation with OpKill or OpTerminateInvocation")
	}
	if n := countOf(fm.capabilities(), spvCapabilityDemoteToHelper); n != 1 {
		t.Errorf("the capability DemoteToHelperInvocation is declared %d times, want 1", n)
	}
	if fm.count(spvOpExtension) != 0 {
		t.Error("the module declares an extension, and SPIR-V 1.6 holds each instruction of the decoder")
	}
	_, _, plain := spirvPair(t, drawVS, drawFS, nil)
	if plain.count(spvOpDemoteToHelperInvocation) != 0 || countOf(plain.capabilities(), spvCapabilityDemoteToHelper) != 0 {
		t.Error("a shader without KILL_IF has a discard or its capability")
	}
}

// notOfEqual returns the number of OpLogicalNot of m whose operand is the result of an OpFOrdEqual.
func notOfEqual(m spvModule) int {
	equal := map[uint32]bool{}
	n := 0
	for _, in := range m.insts {
		switch in.op {
		case spvOpFOrdEqual:
			equal[in.args[1]] = true
		case spvOpLogicalNot:
			if equal[in.args[2]] {
				n++
			}
		}
	}
	return n
}

// TestShaderSPIRVNotEqual verifies the comparison of FSNE and SNE in both stages. naga writes the operator
// "!=" of floats as OpFOrdNotEqual, which is false for a NaN, so the WGSL text for SPIR-V has no such
// operator: the module has OpFOrdEqual and OpLogicalNot of its result, which is true for a NaN. USNE compares
// integers with OpINotEqual. The HLSL and MSL texts keep the operator.
func TestShaderSPIRVNotEqual(t *testing.T) {
	for _, op := range []string{"FSNE", "SNE"} {
		inst := op + " TEMP[0], TEMP[0], TEMP[1]"
		_, vm, fm := spirvPair(t, opVS(inst), opFS(nil, inst), nil)
		for _, s := range []struct {
			what string
			m    spvModule
		}{{"vertex", vm}, {"fragment", fm}} {
			if n := s.m.count(spvOpFOrdNotEqual) + s.m.count(spvOpFUnordNotEqual) + s.m.count(spvOpFUnordEqual); n != 0 {
				t.Errorf("%s %s: %d float comparisons other than OpFOrdEqual for an equality, want 0", op, s.what, n)
			}
			if n := notOfEqual(s.m); n != 1 {
				t.Errorf("%s %s: %d OpLogicalNot of an OpFOrdEqual, want 1", op, s.what, n)
			}
			if n := s.m.count(spvOpLogicalNot); n != 1 {
				t.Errorf("%s %s: %d OpLogicalNot, want 1", op, s.what, n)
			}
		}
		for _, lang := range []gpu3d.ShaderLanguage{gpu3d.ShaderHLSL, gpu3d.ShaderMSL} {
			pair, err := translatePairFor(lang, mustParseShader(t, opVS(inst)), mustParseShader(t, opFS(nil, inst)), nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			requireText(t, op+" vertex "+languageName(lang), pair.vertexSource, []string{" != "}, nil)
			requireText(t, op+" fragment "+languageName(lang), pair.fragmentSource, []string{" != "}, nil)
		}
	}
	inst := "USNE TEMP[0], TEMP[0], TEMP[1]"
	_, vm, fm := spirvPair(t, opVS(inst), opFS(nil, inst), nil)
	for _, m := range []spvModule{vm, fm} {
		if m.count(spvOpINotEqual) != 1 || m.count(spvOpLogicalNot) != 0 || m.count(spvOpFOrdNotEqual) != 0 {
			t.Errorf("USNE: %d OpINotEqual, %d OpLogicalNot, and %d OpFOrdNotEqual, want 1, 0, and 0",
				m.count(spvOpINotEqual), m.count(spvOpLogicalNot), m.count(spvOpFOrdNotEqual))
		}
	}
}

// TestShaderSPIRVRoundBits verifies that ROUND calls round_bits in SPIR-V, in both stages and without a
// loop. naga writes round of WGSL as Round of GLSL.std.450, whose result for a half depends on the driver.
// So no module calls Round or RoundEven. round_bits compares two whole numbers with the one OpFOrdNotEqual of
// the module, see the text of round_bits in tgsi.
func TestShaderSPIRVRoundBits(t *testing.T) {
	rounds := func(m spvModule) int {
		n := 0
		for _, in := range m.insts {
			if in.op == spvOpExtInst && (in.args[3] == spvGLSLRound || in.args[3] == spvGLSLRoundEven) {
				n++
			}
		}
		return n
	}
	inst := "ROUND TEMP[0], TEMP[0]"
	_, vm, fm := spirvPair(t, opVS(inst), opFS(nil, inst), nil)
	for _, m := range []spvModule{vm, fm} {
		if n := rounds(m); n != 0 {
			t.Errorf("%d calls of Round or RoundEven, want 0", n)
		}
		if n := m.count(spvOpFOrdNotEqual); n != 1 {
			t.Errorf("%d OpFOrdNotEqual in a module with round_bits, want the 1 of round_bits", n)
		}
	}
	// Each other rounding opcode keeps the instruction of GLSL.std.450 without a loop.
	_, vm, fm = spirvPair(t, opVS("FLR TEMP[0], TEMP[0]"), opFS(nil, "FLR TEMP[0], TEMP[0]"), nil)
	for _, m := range []spvModule{vm, fm} {
		if m.count(spvOpExtInst) == 0 || m.count(spvOpFOrdNotEqual) != 0 {
			t.Errorf("FLR: %d OpExtInst and %d OpFOrdNotEqual, want a call and no comparison", m.count(spvOpExtInst), m.count(spvOpFOrdNotEqual))
		}
	}
}

// TestShaderSPIRVErrors verifies that each bad input returns an error with the prefix of this package, and no
// module.
func TestShaderSPIRVErrors(t *testing.T) {
	triVS, triFS, _, _ := recordedShaders(t)
	constFS := mustParseShader(t, constantInterpFS)
	stage := func(src string, stage ir.ShaderStage, entry string) func() error {
		return func() error {
			text, name, err := compileSPIRV(src, stage, entry)
			if err != nil && (text != "" || name != "") {
				t.Errorf("got a module of %d bytes and the name %q with the error %v", len(text), name, err)
			}
			return err
		}
	}
	pair := func(vs, fs *tgsi.Shader) func() error {
		return func() error {
			p, err := translatePairFor(gpu3d.ShaderSPIRV, vs, fs, nil, nil, nil)
			if err != nil && p != (shaderPair{}) {
				t.Errorf("got a pair with the error %v", err)
			}
			return err
		}
	}
	cases := []struct {
		name    string
		run     func() error
		text    string // a part of the error text
		wrapped error  // the error wraps this cause, or any cause for errAny
	}{
		{"missing brace", stage(missingBraceWGSL, ir.StageVertex, "vs_main"), "", errAny},
		{"missing entry", stage(validVertexWGSL, ir.StageVertex, "vs_absent"), "", backend.ErrEntryPointNotFound},
		{"wrong stage", stage(validVertexWGSL, ir.StageFragment, "vs_main"), "", backend.ErrEntryPointNotFound},
		{"binding without an entry", stage(bindingWGSL(40), ir.StageFragment, "fs_main"), "", backend.ErrMissingBinding},
		{"wrong stages", pair(triFS, triVS), "VERT", errAny},
		{"constant input", pair(triVS, constFS), "CONSTANT", errAny},
		{"nil shaders", pair(nil, nil), "nil", errAny},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			if err == nil {
				t.Fatal("got no error")
			}
			if !strings.HasPrefix(err.Error(), "virgl: shader: ") {
				t.Fatalf("error %q lacks the prefix virgl: shader:", err)
			}
			if !strings.Contains(err.Error(), c.text) {
				t.Fatalf("error %q lacks %q", err, c.text)
			}
			switch c.wrapped {
			case errAny:
				if errors.Unwrap(err) == nil {
					t.Fatalf("error %q does not wrap its cause", err)
				}
			default:
				if !errors.Is(err, c.wrapped) {
					t.Fatalf("error %q does not wrap %q", err, c.wrapped)
				}
			}
		})
	}
	// The binding 0 has an entry, so the same shader translates with it, into the set of its stage.
	text, _, err := compileSPIRV(bindingWGSL(0), ir.StageFragment, "fs_main")
	if err != nil {
		t.Fatalf("binding 0: %v", err)
	}
	if got, want := parseSPIRV(t, text).bindings(), [][2]uint32{{1, 0}}; !slices.Equal(got, want) {
		t.Errorf("binding 0: bindings %v, want %v", got, want)
	}
}

// fakeModule returns n bytes that start with the header of a SPIR-V module. The other bytes are 0xa5.
func fakeModule(n int) string {
	return string(spvHeaderBytes) + strings.Repeat("\xa5", n-len(spvHeaderBytes))
}

// TestShaderSPIRVSizeLimit verifies the limit of maxSPIRVBytes at its edge, with a translator that returns a
// module of a set size. The limit of a module is the limit of gpu3d, and it is above the limit of a text. A
// result that is no module is refused. No error holds a byte of the module.
func TestShaderSPIRVSizeLimit(t *testing.T) {
	saved := nagaTranslateSPIRV
	t.Cleanup(func() { nagaTranslateSPIRV = saved })
	names := map[string]string{"vs_main": "vs_main"}
	for _, n := range []int{20, maxShaderBytes, maxShaderBytes + 4, maxSPIRVBytes, maxSPIRVBytes + 4, 4 * maxSPIRVBytes} {
		nagaTranslateSPIRV = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
			return fakeModule(n), names, nil
		}
		text, name, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
		desc := gpu3d.PipelineDesc{VertexSource: fakeModule(n), FragmentSource: "f", VertexEntry: "v", FragmentEntry: "f"}
		want := n <= 1<<20
		if (err == nil) != want || (desc.Validate() == nil) != want {
			t.Fatalf("%d bytes of SPIR-V: virgl error %v and gpu3d error %v, want both accepted: %t", n, err, desc.Validate(), want)
		}
		if want && (len(text) != n || name != "vs_main") {
			t.Errorf("%d bytes of SPIR-V: got %d bytes and the name %q", n, len(text), name)
		}
		if !want {
			if text != "" || name != "" {
				t.Errorf("%d bytes of SPIR-V: got %d bytes and the name %q with an error", n, len(text), name)
			}
			if msg := fmt.Sprintf("virgl: shader: SPIR-V module is %d bytes, the limit is 1048576", n); err.Error() != msg {
				t.Errorf("error %q, want %q", err, msg)
			}
		}
	}

	// The texts keep their limit: a text of the size of the largest module is refused.
	savedMSL := nagaTranslateMSL
	t.Cleanup(func() { nagaTranslateMSL = savedMSL })
	nagaTranslateMSL = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		return strings.Repeat("m", maxSPIRVBytes), names, nil
	}
	if _, _, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main"); err == nil || !strings.Contains(err.Error(), "MSL text is 1048576 bytes, the limit is 262144") {
		t.Errorf("a text of 1 MiB: error %v, want the limit of a text", err)
	}

	for _, c := range []struct {
		name   string
		module string
		want   string
	}{
		{"a text", strings.Repeat("\xa5", 64), "virgl: shader: SPIR-V module of 64 bytes has no header of a module"},
		{"only four words", fakeModule(20)[:16], "virgl: shader: SPIR-V module of 16 bytes has no header of a module"},
		{"a byte more than whole words", fakeModule(24) + "\xa5", "virgl: shader: SPIR-V module of 25 bytes has no header of a module"},
		{"empty", "", "virgl: shader: SPIR-V module of 0 bytes has no header of a module"},
	} {
		nagaTranslateSPIRV = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
			return c.module, names, nil
		}
		text, name, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
		if err == nil || err.Error() != c.want || text != "" || name != "" {
			t.Errorf("%s: %d bytes, the name %q, and the error %v, want only %q", c.name, len(text), name, err, c.want)
		}
	}

	// A translator that returns no name of the entry point is an error.
	nagaTranslateSPIRV = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		return fakeModule(20), map[string]string{"other": "other"}, nil
	}
	_, _, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
	if want := "virgl: shader: entry point vs_main has no SPIR-V name"; err == nil || err.Error() != want {
		t.Errorf("error %v, want %q", err, want)
	}
}

// TestShaderSPIRVTranslatorPanic verifies that a panic in the SPIR-V translator becomes an error, in the
// function that the decoder replaces and inside spirv.Compile. The other translators have their own functions.
func TestShaderSPIRVTranslatorPanic(t *testing.T) {
	savedTranslate, savedCompile := nagaTranslateSPIRV, spirvCompile
	t.Cleanup(func() { nagaTranslateSPIRV, spirvCompile = savedTranslate, savedCompile })

	nagaTranslateSPIRV = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
		panic("naga spirv boom")
	}
	text, name, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
	if want := "virgl: shader: translator panic: naga spirv boom"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	if text != "" || name != "" {
		t.Fatalf("got a module of %d bytes and the name %q after a panic", len(text), name)
	}
	if _, _, err := compileHLSL(validVertexWGSL, ir.StageVertex, "vs_main"); err != nil {
		t.Errorf("HLSL after a panic of the SPIR-V translator: %v", err)
	}
	if _, _, err := compileMSL(validVertexWGSL, ir.StageVertex, "vs_main"); err != nil {
		t.Errorf("MSL after a panic of the SPIR-V translator: %v", err)
	}
	pair, err := translatePairFor(gpu3d.ShaderSPIRV, mustParseShader(t, drawVS), mustParseShader(t, drawFS), nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "translator panic") || pair != (shaderPair{}) {
		t.Errorf("pair: error %v, want only the error of the panic", err)
	}

	nagaTranslateSPIRV = savedTranslate
	spirvCompile = func(*ir.Module, spirv.Options) ([]byte, spirv.TranslationInfo, error) {
		var m map[string]int
		m["boom"] = 1 // a runtime error, as a bug of naga gives
		return nil, spirv.TranslationInfo{}, nil
	}
	text, name, err = compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main")
	if err == nil || !strings.HasPrefix(err.Error(), "virgl: shader: translator panic: ") || text != "" || name != "" {
		t.Fatalf("got %d bytes, the name %q, and the error %v, want only the error of the panic", len(text), name, err)
	}

	// A translator of a text that panics does not change SPIR-V.
	spirvCompile = savedCompile
	savedHLSL := nagaTranslate
	t.Cleanup(func() { nagaTranslate = savedHLSL })
	nagaTranslate = func(string, ir.ShaderStage, string) (string, map[string]string, error) { panic("hlsl boom") }
	if _, _, err := compileSPIRV(validVertexWGSL, ir.StageVertex, "vs_main"); err != nil {
		t.Errorf("SPIR-V after a panic of the HLSL translator: %v", err)
	}
}

// TestShaderSPIRVDeterministic verifies that translating the same pair to SPIR-V twice gives the same bytes.
func TestShaderSPIRVDeterministic(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"triangle", triVS, triFS}, {"clear", clearVS, clearFS}} {
		first, err := translatePairFor(gpu3d.ShaderSPIRV, c.vs, c.fs, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			again, err := translatePairFor(gpu3d.ShaderSPIRV, c.vs, c.fs, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if again != first {
				t.Fatalf("%s: run %d differs from the first run", c.name, i+2)
			}
		}
	}
}

// TestShaderSPIRVKeepsNoSource verifies that no string of a pair in SPIR-V points into the WGSL text of
// naga, as TestShaderKeepsNoSource does for HLSL.
func TestShaderSPIRVKeepsNoSource(t *testing.T) {
	var sources []string
	saved := nagaTranslateSPIRV
	t.Cleanup(func() { nagaTranslateSPIRV = saved })
	nagaTranslateSPIRV = func(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
		sources = append(sources, src)
		return saved(src, stage, entry)
	}
	pair, _, _ := spirvPair(t, drawVS, drawFS, nil)
	if len(sources) != 2 {
		t.Fatalf("%d WGSL texts, want 2", len(sources))
	}
	for _, s := range []string{pair.vertexSource, pair.fragmentSource, pair.vertexEntry, pair.fragmentEntry} {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		for _, src := range sources {
			if first := uintptr(unsafe.Pointer(unsafe.StringData(src))); p >= first && p < first+uintptr(len(src)) {
				t.Errorf("a string of %d bytes points into a WGSL text of %d bytes", len(s), len(src))
			}
		}
	}
}

// heavyVertexText returns a vertex shader of 512 instructions, as bigVertexText does. Most instructions are
// inst, in which $D is the destination with a partial mask, and $A and $B are the next two registers.
func heavyVertexText(decls, inst string) string {
	masks := []string{"xy", "xz", "yzw", "w", "x"}
	var b strings.Builder
	b.WriteString("VERT\nDCL IN[0]\nDCL IN[1]\nDCL OUT[0], POSITION\nDCL OUT[1].xyz, GENERIC[0]\n")
	b.WriteString("DCL CONST[0..7]\nDCL TEMP[0..995]\nIMM[0] FLT32 {0, 1, 0, 0}\n" + decls)
	n := 0
	for ; n < 507; n++ {
		dst := fmt.Sprintf("TEMP[%d].%s", n%996, masks[n%len(masks)])
		r := strings.NewReplacer("$D", dst, "$A", fmt.Sprintf("TEMP[%d]", (n+1)%996), "$B", fmt.Sprintf("TEMP[%d]", (n+2)%996))
		fmt.Fprintf(&b, "  %d: %s\n", n, r.Replace(inst))
	}
	for _, inst := range []string{
		"MOV OUT[0].xy, IN[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx",
		"MOV OUT[0].w, IMM[0].yyyy",
		"MOV OUT[1].xyz, TEMP[0].xyzx",
	} {
		fmt.Fprintf(&b, "  %d: %s\n", n, inst)
		n++
	}
	fmt.Fprintf(&b, "  %d: END\n", n)
	return b.String()
}

// blendVertexText is a vertex shader of 512 instructions whose text is above the limit in HLSL and in MSL.
// Each LRP has a clamp, a partial mask, and three operands with a sign and an absolute value.
func blendVertexText() string {
	return heavyVertexText("", "LRP_SAT $D, -|$A.xyzw|, -|CONST[0].yxwz|, -|$B.wzyx|")
}

// indirectVertexText is a vertex shader of 512 instructions whose module is near the limit of a module. Each
// MAD has a clamp, a partial mask, and three indirect operands, and each of them has its check of the bounds.
func indirectVertexText() string {
	return heavyVertexText("DCL ADDR[0]\n", "MAD_SAT $D, -|CONST[ADDR[0].x+1]|, -|CONST[ADDR[0].y+2].yxwz|, -|CONST[ADDR[0].z+3].wzyx|")
}

// TestShaderSPIRVLargest translates the largest shaders of the tests to SPIR-V. A module has more bytes
// than a text, so its limit is higher: with naga v0.22.12, the shader of bigVertexText has 283 KiB of SPIR-V
// and 203 KiB of HLSL. The limit of a module is four times the limit of a text, so a shader whose text is
// above the limit in HLSL and in MSL can have a module inside the limit: blendVertexText has 487 KiB, and
// indirectVertexText has 943 KiB. A module above the limit is refused, as a text is.
func TestShaderSPIRVLargest(t *testing.T) {
	_, triFS, _, _ := recordedShaders(t)
	for _, c := range []struct {
		name, text string
		texts      bool // the shader has a text inside the limit in HLSL
	}{{"MAD", bigVertexText(), true}, {"LRP", blendVertexText(), false}, {"indirect MAD", indirectVertexText(), false}} {
		vs := mustParseShader(t, c.text)
		pair, err := translatePairFor(gpu3d.ShaderSPIRV, vs, triFS, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		t.Logf("%s: SPIR-V bytes: vertex %d, fragment %d", c.name, len(pair.vertexSource), len(pair.fragmentSource))
		requireSPIRV(t, c.name+" vertex", pair.vertexSource, spvExecutionModelVertex, "vs_main")
		if n := len(pair.vertexSource); n <= maxShaderBytes || n > maxSPIRVBytes {
			t.Errorf("%s: the vertex module has %d bytes, want above %d and at most %d", c.name, n, maxShaderBytes, maxSPIRVBytes)
		}
		desc := gpu3d.PipelineDesc{VertexSource: pair.vertexSource, FragmentSource: pair.fragmentSource,
			VertexEntry: pair.vertexEntry, FragmentEntry: pair.fragmentEntry}
		if err := desc.Validate(); err != nil {
			t.Errorf("%s: descriptor: %v", c.name, err)
		}
		_, err = translatePairFor(gpu3d.ShaderHLSL, vs, triFS, nil, nil, nil)
		if (err == nil) != c.texts {
			t.Errorf("%s: HLSL error %v, want a text inside the limit: %t", c.name, err, c.texts)
		}
		if err != nil && !strings.HasSuffix(err.Error(), ", the limit is 262144") {
			t.Errorf("%s: HLSL error %q, want the error of the size limit", c.name, err)
		}
	}

	// Two indirect operands more for each instruction give a module above the limit.
	over := heavyVertexText("DCL ADDR[0]\n", "LRP_SAT $D, -|CONST[ADDR[0].x+1]|, -|CONST[ADDR[0].y+2].yxwz|, -|CONST[ADDR[0].z+3].wzyx|")
	pair, err := translatePairFor(gpu3d.ShaderSPIRV, mustParseShader(t, over), triFS, nil, nil, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "virgl: shader: SPIR-V module is ") || !strings.HasSuffix(err.Error(), ", the limit is 1048576") {
		t.Errorf("error %v, want the error of the size limit of a module", err)
	}
	if pair != (shaderPair{}) {
		t.Errorf("got a pair of %d and %d bytes with the error", len(pair.vertexSource), len(pair.fragmentSource))
	}
}

// TestPairLanguageSPIRV verifies that the decoder gives a device with gpu3d.ShaderSPIRV the modules of its
// two stages, and that the descriptor is valid.
func TestPairLanguageSPIRV(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	dev.lang = gpu3d.ShaderSPIRV
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	desc := dev.descs[0]
	requireSPIRV(t, "vertex module", desc.VertexSource, spvExecutionModelVertex, "vs_main")
	requireSPIRV(t, "fragment module", desc.FragmentSource, spvExecutionModelFragment, "fs_main")
	if desc.VertexEntry != "vs_main" || desc.FragmentEntry != "fs_main" {
		t.Errorf("entries %q and %q, want vs_main and fs_main", desc.VertexEntry, desc.FragmentEntry)
	}
	if err := desc.Validate(); err != nil {
		t.Errorf("descriptor: %v", err)
	}
}

// Draw modes of DRAW_VBO.
const (
	modePoints    = 0
	modeLines     = 1
	modeTriangles = 4
)

// modeDraw returns a non-indexed draw of count vertices of the mode.
func modeDraw(mode, count uint32) []uint32 {
	return drawCmd(0, count, mode, 0, 1, 0, 0, 0, 0, 0, 0, 0)
}

// descOf returns the descriptor of the pipeline of the draw i of dev.
func descOf(t *testing.T, dev *drawDevice, i int) gpu3d.PipelineDesc {
	t.Helper()
	var n int
	if _, err := fmt.Sscanf(pipeName(t, dev.draws[i].Pipeline), "pipeline%d", &n); err != nil {
		t.Fatal(err)
	}
	return dev.descs[n-1]
}

// TestPipelineKeyTopology verifies that the topology is a part of the pipeline only on a device with
// gpu3d.ShaderSPIRV. Vulkan builds the topology into a pipeline, so each topology gets its own pipeline
// with that topology. Direct3D 11 and Metal read the topology at the draw, so their draws share one pipeline
// with the zero topology. The shaders are the same, so one pair is translated.
func TestPipelineKeyTopology(t *testing.T) {
	modes := []struct {
		mode uint32
		want gpu3d.Topology
	}{
		{modeTriangles, gpu3d.TopologyTriangles}, {modeLines, gpu3d.TopologyLines}, {modePoints, gpu3d.TopologyPoints},
		{modeLines, gpu3d.TopologyLines}, {modeTriangles, gpu3d.TopologyTriangles}, {modePoints, gpu3d.TopologyPoints},
	}
	for _, c := range []struct {
		lang  gpu3d.ShaderLanguage
		pipes []int // pipelines after each draw
		keyed bool  // the descriptor has the topology of the draw
	}{
		{gpu3d.ShaderSPIRV, []int{1, 2, 3, 3, 3, 3}, true},
		{gpu3d.ShaderHLSL, []int{1, 1, 1, 1, 1, 1}, false},
		{gpu3d.ShaderMSL, []int{1, 1, 1, 1, 1, 1}, false},
	} {
		t.Run(languageName(c.lang), func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			dev.lang = c.lang
			for i, m := range modes {
				mustSubmit(t, dec, modeDraw(m.mode, 6))
				wantCounts(t, dev, c.pipes[i], i+1)
				if got := dev.draws[i].Topology; got != m.want {
					t.Errorf("draw %d: topology %d of the draw, want %d", i, got, m.want)
				}
				want := gpu3d.TopologyTriangles
				if c.keyed {
					want = m.want
				}
				desc := descOf(t, dev, i)
				if desc.Topology != want {
					t.Errorf("draw %d: topology %d of the pipeline, want %d", i, desc.Topology, want)
				}
				if desc.StaticStrideMode || desc.StaticStrides != [16]int{} {
					t.Errorf("draw %d: static stride mode %t and static strides %v, want none for the stride 24", i, desc.StaticStrideMode, desc.StaticStrides)
				}
				if err := desc.Validate(); err != nil {
					t.Errorf("draw %d: descriptor: %v", i, err)
				}
			}
			if n := len(dec.fam.pairs.pairs); n != 1 {
				t.Errorf("%d translated pairs, want 1", n)
			}
			for k := range dec.pipelines {
				if !c.keyed && (k.topology != 0 || k.staticStrideMode || k.staticStrides != [maxVertexBindings]int{}) {
					t.Errorf("a key has the topology %d, the static stride mode %t, and the static strides %v, want zeros", k.topology, k.staticStrideMode, k.staticStrides)
				}
			}
		})
	}

	// Two keys that differ only in the topology, only in a static stride, or only in the static stride mode
	// are two keys. The mode with each stride 0 fixes the stride 0, which is not the stride of each draw.
	a := pipelineKey{}
	b, c, e := a, a, a
	b.topology = gpu3d.TopologyLines
	c.staticStrideMode, c.staticStrides[3] = true, 8
	e.staticStrideMode = true
	if a == b || a == c || b == c || a == e || c == e {
		t.Error("the topology, a static stride, or the static stride mode is not a part of the key")
	}
	if d := b.desc(shaderPair{}); d.Topology != gpu3d.TopologyLines || d.StaticStrideMode || d.StaticStrides != [16]int{} {
		t.Errorf("descriptor %+v, want lines and no static stride", d)
	}
	if d := c.desc(shaderPair{}); d.Topology != gpu3d.TopologyTriangles || !d.StaticStrideMode || d.StaticStrides != [16]int{3: 8} {
		t.Errorf("descriptor %+v, want triangles and the static stride 8 of buffer 3", d)
	}
	if d := e.desc(shaderPair{}); !d.StaticStrideMode || d.StaticStrides != [16]int{} {
		t.Errorf("descriptor %+v, want the static stride mode with each stride 0", d)
	}
}

// TestPipelineKeyStaticStrides verifies the strides that a pipeline of a device with gpu3d.ShaderSPIRV
// fixes. The elements of the fixture end at byte 24 of a vertex. Vulkan refuses a stride of a draw that is
// above 0 and below that end, so such a stride is a part of the pipeline. The stride 0 and each stride of 24
// or more stay a value of the draw, and their draws share one pipeline. A stride that is not a multiple of 4
// is no static stride: the device refuses the draw, as on each other device. Direct3D 11 and Metal take
// each stride at the draw, so they make one pipeline.
func TestPipelineKeyStaticStrides(t *testing.T) {
	steps := []struct {
		stride uint32
		static int // static stride of buffer 0 on a device with gpu3d.ShaderSPIRV
		pipes  int // pipelines of that device after the draw
	}{
		{24, 0, 1}, {0, 0, 1}, {28, 0, 1}, {2048, 0, 1},
		{4, 4, 2}, {20, 20, 3}, {24, 0, 3}, {4, 4, 3}, {8, 8, 4}, {12, 12, 5}, {16, 16, 6}, {0, 0, 6},
	}
	for _, c := range []struct {
		lang  gpu3d.ShaderLanguage
		keyed bool
	}{{gpu3d.ShaderSPIRV, true}, {gpu3d.ShaderHLSL, false}, {gpu3d.ShaderMSL, false}} {
		t.Run(languageName(c.lang), func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			dev.lang = c.lang
			for i, s := range steps {
				mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{s.stride, 0, 2}), plainDraw(3)))
				pipes, static := 1, 0
				if c.keyed {
					pipes, static = s.pipes, s.static
				}
				wantCounts(t, dev, pipes, i+1)
				desc := descOf(t, dev, i)
				if want := ([16]int{0: static}); desc.StaticStrides != want || desc.StaticStrideMode != (static != 0) {
					t.Errorf("stride %d: static stride mode %t and static strides %v, want %t and %v", s.stride, desc.StaticStrideMode, desc.StaticStrides, static != 0, want)
				}
				if got := dev.draws[i].VertexBuffers[0].Stride; got != int(s.stride) {
					t.Errorf("stride %d: the draw has the stride %d", s.stride, got)
				}
				if desc.Topology != gpu3d.TopologyTriangles {
					t.Errorf("stride %d: topology %d, want triangles", s.stride, desc.Topology)
				}
				if err := desc.Validate(); err != nil {
					t.Errorf("stride %d: descriptor: %v", s.stride, err)
				}
			}
			if n := len(dec.fam.pairs.pairs); n != 1 {
				t.Errorf("%d translated pairs, want 1", n)
			}

			// A stride of 6 is below the end of the elements, and it is no multiple of 4. The device refuses
			// the draw, and the decoder makes no pipeline with a static stride that gpu3d refuses.
			before := len(dev.descs)
			err := dec.Submit(flat(setVertexBuffersCmd([3]uint32{6, 0, 2}), plainDraw(3)))
			wantCommandErr(t, err, 1, "DRAW_VBO", "VertexBuffer.Stride 6 is not a multiple of 4")
			if len(dev.descs) != before {
				t.Errorf("the refused draw made %d pipelines", len(dev.descs)-before)
			}
		})
	}
}

// stridePair is a vertex layout of two vertex buffers for the tests of the static strides: element 0 reads
// two floats at byte 0 of buffer 0, so buffer 0 ends at byte 8, and element 1 reads four floats at byte 4 of
// buffer 2, so buffer 2 ends at byte 20. No element reads buffer 1. The buffers 0, 1, and 2 are the
// resources 2, 8, and 9, and the resources 8 and 9 have size bytes.
func stridePair(t *testing.T, dec *Decoder, size uint32) {
	t.Helper()
	mustCreateResource(t, dec, bufArgs(8, size))
	mustCreateResource(t, dec, bufArgs(9, size))
	mustSubmit(t, dec, flat(vertexElementsCmd(20,
		[4]uint32{0, 0, 0, proto.FormatR32G32Float},
		[4]uint32{4, 0, 2, proto.FormatR32G32B32A32Float}),
		bindObjCmd(proto.ObjectVertexElements, 20)))
}

// stridePairDraw returns the commands of one draw of stridePair with the stride of each of the three
// vertex buffers.
func stridePairDraw(strides [3]uint32) []uint32 {
	return flat(setVertexBuffersCmd(
		[3]uint32{strides[0], 0, 2}, [3]uint32{strides[1], 0, 8}, [3]uint32{strides[2], 0, 9}), plainDraw(3))
}

// TestPipelineKeyStaticStrideBuffers verifies the static strides of a draw by the elements that read each
// vertex buffer. The end of a buffer is the end of its last element. One stride above 0 and below the end
// of its buffer turns the static stride mode on, and the pipeline then holds the stride of each buffer that
// an element reads, also a stride that holds its elements and a stride of 0: Vulkan sets all strides at the
// draw or none. A buffer that no element reads has no end, so it has no static stride, and the draw gives
// it the stride 0.
func TestPipelineKeyStaticStrideBuffers(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	dev.lang = gpu3d.ShaderSPIRV
	stridePair(t, dec, 96)
	steps := []struct {
		strides [3]uint32
		mode    bool
		want    [16]int
		pipes   int
	}{
		{[3]uint32{8, 4, 20}, false, [16]int{}, 1},
		{[3]uint32{4, 4, 20}, true, [16]int{0: 4, 2: 20}, 2},
		{[3]uint32{8, 4, 16}, true, [16]int{0: 8, 2: 16}, 3},
		{[3]uint32{4, 4, 4}, true, [16]int{0: 4, 2: 4}, 4},
		{[3]uint32{0, 4, 0}, false, [16]int{}, 4},
		{[3]uint32{12, 8, 24}, false, [16]int{}, 4},
		{[3]uint32{4, 12, 20}, true, [16]int{0: 4, 2: 20}, 4},
		// The other buffer of a draw with a short stride has a static stride too, and each value of it is
		// another pipeline: a stride of 0, and a stride that holds the elements.
		{[3]uint32{0, 4, 16}, true, [16]int{0: 0, 2: 16}, 5},
		{[3]uint32{12, 4, 16}, true, [16]int{0: 12, 2: 16}, 6},
		{[3]uint32{4, 4, 0}, true, [16]int{0: 4, 2: 0}, 7},
		{[3]uint32{8, 4, 16}, true, [16]int{0: 8, 2: 16}, 7},
	}
	for i, s := range steps {
		mustSubmit(t, dec, stridePairDraw(s.strides))
		wantCounts(t, dev, s.pipes, i+1)
		desc := descOf(t, dev, i)
		if desc.StaticStrideMode != s.mode || desc.StaticStrides != s.want {
			t.Errorf("strides %v: static stride mode %t and static strides %v, want %t and %v", s.strides, desc.StaticStrideMode, desc.StaticStrides, s.mode, s.want)
		}
		if err := desc.Validate(); err != nil {
			t.Errorf("strides %v: descriptor: %v", s.strides, err)
		}
		vbs := dev.draws[i].VertexBuffers
		if len(vbs) != 3 || vbs[0].Stride != int(s.strides[0]) || vbs[1].Stride != 0 || vbs[2].Stride != int(s.strides[2]) {
			t.Errorf("strides %v: vertex buffers %+v, want the strides of the buffers 0 and 2, and 0 for buffer 1", s.strides, vbs)
		}
		// The strides of the pipeline are the strides of the draw, which a Vulkan device requires.
		for _, slot := range []int{0, 2} {
			if s.mode && desc.StaticStrides[slot] != vbs[slot].Stride {
				t.Errorf("strides %v: static stride %d of buffer %d, the draw has %d", s.strides, desc.StaticStrides[slot], slot, vbs[slot].Stride)
			}
		}
	}

	// A stride that is no multiple of 4 next to a short stride of the other buffer fixes nothing. The device
	// refuses the draw, and the decoder makes no pipeline with a static stride that gpu3d refuses.
	before := len(dev.descs)
	err := dec.Submit(stridePairDraw([3]uint32{6, 4, 16}))
	wantCommandErr(t, err, 1, "DRAW_VBO", "VertexBuffer.Stride 6 is not a multiple of 4")
	if len(dev.descs) != before {
		t.Errorf("the refused draw made %d pipelines", len(dev.descs)-before)
	}
}

// TestPipelineKeyMixedStrideLimit verifies that each set of strides of a draw with a short stride is one
// key of the pipeline cache, so the limit of maxSubmitPipelines new pipelines of one submit bounds the
// pipelines that a Vulkan device creates. Buffer 2 keeps the short stride 4, and buffer 0 changes its
// stride, which is no short stride by itself.
//
// A device that created a pipeline for each set of strides at the draw, behind one key of the decoder,
// would create a pipeline for each of the draws of the first submit, which has no new key after the fifth
// draw.
func TestPipelineKeyMixedStrideLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	dev.lang = gpu3d.ShaderSPIRV
	stridePair(t, dec, 96)

	// 513 draws with five sets of strides are five pipelines, and each later draw takes one from the cache.
	cycle := []uint32{8, 12, 16, 20, 24}
	var words []uint32
	for i := range maxSubmitPipelines + 1 {
		words = append(words, stridePairDraw([3]uint32{cycle[i%len(cycle)], 4, 4})...)
	}
	mustSubmit(t, dec, words)
	wantCounts(t, dev, len(cycle), maxSubmitPipelines+1)
	if len(dec.pipelines) != len(cycle) {
		t.Errorf("%d cached pipelines after the five sets of strides, want %d", len(dec.pipelines), len(cycle))
	}
	for i, desc := range dev.descs {
		if want := ([16]int{0: int(cycle[i]), 2: 4}); !desc.StaticStrideMode || desc.StaticStrides != want {
			t.Errorf("pipeline %d: static stride mode %t and static strides %v, want %v", i, desc.StaticStrideMode, desc.StaticStrides, want)
		}
	}
	// The same draws again create nothing.
	mustSubmit(t, dec, words)
	wantCounts(t, dev, len(cycle), 2*(maxSubmitPipelines+1))

	// Each of the 513 strides of buffer 0 from 0 to 2048 is a new set of strides, so a new key. One submit
	// creates 512 pipelines, and the device never sees the last one.
	dec, dev = newDrawFixture(t, "")
	dev.lang = gpu3d.ShaderSPIRV
	stridePair(t, dec, 96)
	words = words[:0]
	for stride := uint32(0); stride <= maxBindingStride; stride += vertexStrideAlign {
		words = append(words, stridePairDraw([3]uint32{stride, 4, 4})...)
	}
	if n := maxBindingStride/vertexStrideAlign + 1; n != maxSubmitPipelines+1 {
		t.Fatalf("the test has %d strides, want %d", n, maxSubmitPipelines+1)
	}
	wantCommandErr(t, dec.Submit(words), 2*maxSubmitPipelines+1, "DRAW_VBO",
		fmt.Sprintf("submit has %d new pipelines, the limit is %d", maxSubmitPipelines+1, maxSubmitPipelines))
	wantCounts(t, dev, maxSubmitPipelines, maxSubmitPipelines)
	seen := map[[16]int]bool{}
	for i, desc := range dev.descs {
		if !desc.StaticStrideMode || desc.StaticStrides[2] != 4 || seen[desc.StaticStrides] {
			t.Fatalf("pipeline %d: static stride mode %t and static strides %v, want a new set with the stride 4 of buffer 2", i, desc.StaticStrideMode, desc.StaticStrides)
		}
		seen[desc.StaticStrides] = true
	}
}

// allOpcodes lists one instruction for each opcode of tgsi that both stages take. Each one reads and writes
// TEMP[0] and TEMP[1].
var allOpcodes = []string{
	"ADD TEMP[0], TEMP[0], TEMP[1]", "MUL TEMP[0], TEMP[0], TEMP[1]", "MAD TEMP[0], TEMP[0], TEMP[1], TEMP[0]",
	"DP2 TEMP[0].x, TEMP[0], TEMP[1]", "DP3 TEMP[0].y, TEMP[0], TEMP[1]", "DP4 TEMP[0].w, TEMP[0], TEMP[1]",
	"MIN TEMP[0], TEMP[0], TEMP[1]", "MAX TEMP[0], TEMP[0], TEMP[1]", "RCP TEMP[0], TEMP[0].xxxx", "RSQ TEMP[0], TEMP[0].yyyy",
	"FLR TEMP[0], TEMP[0]", "FRC TEMP[0], TEMP[0]", "LRP TEMP[0], TEMP[0], TEMP[1], TEMP[0]",
	"SLT TEMP[0], TEMP[0], TEMP[1]", "SGE TEMP[0], TEMP[0], TEMP[1]", "SEQ TEMP[0], TEMP[0], TEMP[1]",
	"SNE TEMP[0], TEMP[0], -TEMP[1]", "SGT TEMP[0], TEMP[0], TEMP[1]", "SLE TEMP[0], TEMP[0], TEMP[1]",
	"CMP TEMP[0], TEMP[0], TEMP[1], TEMP[0]", "SSG TEMP[0], -TEMP[0]", "DIV_SAT TEMP[0], TEMP[0], TEMP[1]",
	"POW TEMP[0], TEMP[0].xxxx, TEMP[1].yyyy", "EX2 TEMP[0], TEMP[0].xxxx", "LG2 TEMP[0], |TEMP[0].xxxx|",
	"SQRT_SAT TEMP[0], TEMP[0].yyyy", "SIN TEMP[0], TEMP[0].xxxx", "COS TEMP[0].z, -TEMP[0].xxxx",
	"TRUNC TEMP[0], -TEMP[0]", "CEIL TEMP[0], TEMP[0]", "ROUND TEMP[0], |TEMP[0]|", "I2F TEMP[0], TEMP[1]", "U2F_SAT TEMP[0], TEMP[1]",
	"FSLT TEMP[0], TEMP[0], -TEMP[1]", "FSEQ TEMP[0], TEMP[0], TEMP[1]", "FSGE TEMP[0], TEMP[0], |TEMP[1]|", "FSNE TEMP[0], TEMP[0], TEMP[1]",
	"ISLT TEMP[0], TEMP[1], TEMP[0]", "ISGE TEMP[0], TEMP[0], TEMP[1]", "USLT TEMP[0], TEMP[1], TEMP[0]", "USGE TEMP[0], TEMP[1], TEMP[0]",
	"USEQ TEMP[0], TEMP[1], TEMP[0]", "USNE TEMP[0].x, TEMP[1], TEMP[0].wwww", "UCMP TEMP[0], TEMP[1], TEMP[0], TEMP[1]",
	"AND TEMP[0], TEMP[1], TEMP[0]", "OR TEMP[0], TEMP[0], TEMP[1]", "XOR TEMP[0].yw, TEMP[1], TEMP[0]", "NOT TEMP[0], TEMP[1]",
	"UADD TEMP[0].xy, TEMP[1], TEMP[0].xxxx", "INEG TEMP[0], TEMP[1].wzyx", "UMUL TEMP[0], TEMP[1], TEMP[0]",
	"UMAD TEMP[0], TEMP[1], TEMP[0], TEMP[1]", "UDIV TEMP[0], TEMP[1], TEMP[0].wwww", "UMOD TEMP[0], TEMP[1], TEMP[0].wwww",
	"IDIV TEMP[0], TEMP[1], TEMP[0].wwww", "MOD TEMP[0], TEMP[1], TEMP[0].wwww", "SHL TEMP[0], TEMP[1], TEMP[0]",
	"USHR TEMP[0], TEMP[1], TEMP[0].wwww", "ISHR TEMP[0], TEMP[1], TEMP[0].yyyy", "IMIN TEMP[0], TEMP[1], TEMP[0].xxxx",
	"IMAX TEMP[0], TEMP[1], TEMP[0].xxxx", "UMIN TEMP[0], TEMP[0], TEMP[1]", "UMAX TEMP[0], TEMP[1], TEMP[0]",
	"IABS TEMP[0], TEMP[1]", "ISSG TEMP[0], TEMP[1]", "F2I TEMP[0], -|TEMP[0]|", "F2U TEMP[0], TEMP[0]",
}

// spirvCorpus returns the pairs of TGSI texts whose modules TestShaderSPIRVValidator gives to spirv-val: each
// opcode in both stages, the branches and the loops, the samplers of both stages, the constants, an unsigned
// input, 16 varyings, and the largest shaders.
func spirvCorpus(t *testing.T) []struct {
	name   string
	vs, fs string
	inputs []tgsi.InputType
} {
	t.Helper()
	sampler := []string{"DCL SAMP[0]", "DCL SVIEW[0], 2D, FLOAT"}
	indirect := []string{"DCL CONST[0..3]", "DCL ADDR[0]"}
	flow := []string{
		"FSNE TEMP[1], TEMP[0], TEMP[0]", "UIF TEMP[1].xxxx :0", "ROUND TEMP[0], TEMP[0]", "ELSE :0", "FLR TEMP[0], TEMP[0]", "ENDIF",
		"BGNLOOP :0", "FRC TEMP[1], TEMP[0]", "F2I TEMP[1], TEMP[1]", "BGNLOOP :0", "CEIL TEMP[0], TEMP[0]", "BRK", "ENDLOOP :0",
		"UIF TEMP[1].yyyy :0", "BRK", "ENDIF", "TRUNC TEMP[0], TEMP[0]", "ROUND TEMP[0], TEMP[0]", "ENDLOOP :0",
	}
	varVS, varFS := varyingsPair(16)
	const uintVS = "VERT\nDCL IN[0]\nDCL IN[1]\nDCL CONST[0]\nDCL OUT[0], POSITION\nDCL OUT[1], GENERIC[0]\nIMM[0] FLT32 {0, 1, 0, 0}\n" +
		"  0: MOV OUT[0].xy, IN[0].xyxx\n  1: MOV OUT[0].z, IMM[0].xxxx\n  2: MOV OUT[0].w, IMM[0].yyyy\n  3: MUL OUT[1], IN[1], CONST[0]\n  4: END\n"
	return []struct {
		name   string
		vs, fs string
		inputs []tgsi.InputType
	}{
		{"draw", drawVS, drawFS, nil},
		{"opcodes", opVS(allOpcodes...), opFS(nil, allOpcodes...), nil},
		{"flow", opVS(flow...), opFS(nil, flow...), nil},
		{"samplers", texVS, opFS(sampler, "TEX TEMP[1], TEMP[0], SAMP[0], 2D", "TXB TEMP[0], TEMP[1], SAMP[0], 2D",
			"BGNLOOP :0", "TEX TEMP[0], TEMP[0], SAMP[0], 2D", "BRK", "ENDLOOP :0"), nil},
		{"sampler unit 15", unitVS(15), unitFS(15, true), nil},
		{"fragment functions", drawVS, opFS(nil, "DDX TEMP[1], TEMP[0]", "DDY TEMP[0], TEMP[1]", "KILL_IF TEMP[0].xxxx", "DDX TEMP[0], TEMP[0]"), nil},
		{"indirect constants", drawVS, opFS(indirect, "UARL ADDR[0].x, TEMP[0].xxxx", "MOV TEMP[0], CONST[ADDR[0].x+1]"), nil},
		{"4095 vertex constants", lastConstantVS(4095), varyingFS, nil},
		{"unsigned input", uintVS, drawFS, []tgsi.InputType{tgsi.InputFloat, tgsi.InputUint}},
		{"16 varyings", varVS, varFS, nil},
		{"512 instructions of MAD", bigVertexText(), drawFS, nil},
		{"512 instructions of LRP", blendVertexText(), drawFS, nil},
		{"512 instructions of indirect MAD", indirectVertexText(), drawFS, nil},
	}
}

// TestShaderSPIRVCorpus translates each pair of spirvCorpus and verifies the layout of its modules.
func TestShaderSPIRVCorpus(t *testing.T) {
	for _, c := range spirvCorpus(t) {
		t.Run(c.name, func(t *testing.T) {
			pair, _, _ := spirvPair(t, c.vs, c.fs, c.inputs)
			desc := gpu3d.PipelineDesc{VertexSource: pair.vertexSource, FragmentSource: pair.fragmentSource,
				VertexEntry: pair.vertexEntry, FragmentEntry: pair.fragmentEntry}
			if err := desc.Validate(); err != nil {
				t.Errorf("descriptor: %v", err)
			}
		})
	}
}

// spirvValVariable names the environment variable that holds the command of spirv-val, the validator of
// SPIRV-Tools. The command reads a module from its standard input. An example runs the validator of a
// container: "docker run --rm -i IMAGE spirv-val". Without the variable, the test runs the spirv-val of
// PATH.
const spirvValVariable = "GGFX_SPIRV_VAL"

// spirvValCommand returns the command of spirv-val, or nil when the system has none.
func spirvValCommand() []string {
	if v := strings.Fields(os.Getenv(spirvValVariable)); len(v) > 0 {
		return v
	}
	if p, err := exec.LookPath("spirv-val"); err == nil {
		return []string{p}
	}
	return nil
}

// TestShaderSPIRVValidator gives each module of spirvCorpus and of the recorded pairs to spirv-val with the
// rules of Vulkan 1.3. The validator verifies what the tests of this file cannot: each rule of SPIR-V and of
// Vulkan for a module, with the execution mode that preserveNaN adds. The test needs spirv-val, see
// spirvValVariable.
func TestShaderSPIRVValidator(t *testing.T) {
	command := spirvValCommand()
	if command == nil {
		t.Skipf("no spirv-val in PATH, and %s is not set", spirvValVariable)
	}
	validate := func(t *testing.T, what, module string) {
		t.Helper()
		cmd := exec.Command(command[0], append(command[1:], "--target-env", "vulkan1.3")...)
		cmd.Stdin = strings.NewReader(module)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: spirv-val refuses the module of %d bytes: %v\n%s", what, len(module), err, out)
		}
	}
	// The validator must refuse a module, or the test proves nothing.
	bad := exec.Command(command[0], append(command[1:], "--target-env", "vulkan1.3")...)
	bad.Stdin = strings.NewReader(fakeModule(64))
	if out, err := bad.CombinedOutput(); err == nil {
		t.Fatalf("spirv-val accepts a module that is not valid:\n%s", out)
	}

	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	for _, c := range []struct {
		name   string
		vs, fs *tgsi.Shader
	}{{"recorded triangle", triVS, triFS}, {"recorded clear", clearVS, clearFS}} {
		t.Run(c.name, func(t *testing.T) {
			pair, err := translatePairFor(gpu3d.ShaderSPIRV, c.vs, c.fs, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			validate(t, "vertex", pair.vertexSource)
			validate(t, "fragment", pair.fragmentSource)
		})
	}
	for _, c := range spirvCorpus(t) {
		t.Run(c.name, func(t *testing.T) {
			pair, _, _ := spirvPair(t, c.vs, c.fs, c.inputs)
			validate(t, "vertex", pair.vertexSource)
			validate(t, "fragment", pair.fragmentSource)
		})
	}

	// A view with a swizzle adds the code of the swizzle to the module.
	t.Run("swizzled views", func(t *testing.T) {
		views := []tgsi.Swizzle{{0, tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleOne}}
		pair, err := translatePairFor(gpu3d.ShaderSPIRV, mustParseShader(t, texVS), mustParseShader(t, texFS), nil, views, views)
		if err != nil {
			t.Fatal(err)
		}
		validate(t, "vertex", pair.vertexSource)
		validate(t, "fragment", pair.fragmentSource)
	})
}
