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
	"encoding/binary"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// objectRecordings lists the recordings that the object tests replay.
var objectRecordings = []string{
	"testdata/clear.stream",
	"testdata/triangle.stream",
	"testdata/limited/clear.stream",
	"testdata/limited/triangle.stream",
	"testdata/limited/scene.stream",
}

// triangleCounts and clearCounts hold the object counts of the README files.
var (
	triangleCounts = map[uint8]int{
		proto.ObjectBlend:          1,
		proto.ObjectRasterizer:     1,
		proto.ObjectDSA:            1,
		proto.ObjectShader:         2,
		proto.ObjectVertexElements: 1,
		proto.ObjectSurface:        1,
	}
	clearCounts = map[uint8]int{proto.ObjectShader: 2, proto.ObjectSurface: 1}
)

// bitField is one field of a state word: its name, its first bit, its width, and its reader.
type bitField[T any] struct {
	name  string
	shift uint
	width uint
	get   func(T) uint32
}

// blendBits lists the fields of one blend target word (virgl S2 layout).
var blendBits = []bitField[gpu3d.Blend]{
	{"enable", 0, 1, func(b gpu3d.Blend) uint32 { return boolBit(b.Enable) }},
	{"RGB function", 1, 3, func(b gpu3d.Blend) uint32 { return uint32(b.OpRGB) }},
	{"RGB source", 4, 5, func(b gpu3d.Blend) uint32 { return uint32(b.SrcRGB) }},
	{"RGB destination", 9, 5, func(b gpu3d.Blend) uint32 { return uint32(b.DstRGB) }},
	{"alpha function", 14, 3, func(b gpu3d.Blend) uint32 { return uint32(b.OpA) }},
	{"alpha source", 17, 5, func(b gpu3d.Blend) uint32 { return uint32(b.SrcA) }},
	{"alpha destination", 22, 5, func(b gpu3d.Blend) uint32 { return uint32(b.DstA) }},
	{"color mask", 27, 4, func(b gpu3d.Blend) uint32 { return uint32(b.WriteMask) }},
}

// rasterBits lists the fields of the first rasterizer word (virgl S0 layout).
var rasterBits = []bitField[rasterizerObject]{
	{"flat shade", 0, 1, func(r rasterizerObject) uint32 { return boolBit(r.flatShade) }},
	{"clip half Z", 2, 1, func(r rasterizerObject) uint32 { return boolBit(r.clipHalfZ) }},
	{"discard", 3, 1, func(r rasterizerObject) uint32 { return boolBit(r.discard) }},
	{"cull face", 8, 2, func(r rasterizerObject) uint32 { return uint32(r.cullFace) }},
	{"fill front", 10, 2, func(r rasterizerObject) uint32 { return uint32(r.fillFront) }},
	{"fill back", 12, 2, func(r rasterizerObject) uint32 { return uint32(r.fillBack) }},
	{"scissor", 14, 1, func(r rasterizerObject) uint32 { return boolBit(r.scissor) }},
	{"front CCW", 15, 1, func(r rasterizerObject) uint32 { return boolBit(r.frontCCW) }},
}

// boolBit returns 1 for true and 0 for false.
func boolBit(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// submitWords returns the command words of each SUBMIT_CMD message of a recording.
func submitWords(tb testing.TB, path string) [][]uint32 {
	tb.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		tb.Fatal(err)
	}
	var out [][]uint32
	for _, m := range msgs {
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != proto.MsgSubmitCmd {
			continue
		}
		words, err := proto.Words(m.Data[8:])
		if err != nil {
			tb.Fatalf("%s: %v", path, err)
		}
		out = append(out, words)
	}
	return out
}

// isObjectCommand reports whether the object table applies a command.
func isObjectCommand(cmd uint8) bool {
	switch cmd {
	case proto.CmdCreateObject, proto.CmdBindObject, proto.CmdBindShader, proto.CmdDestroyObject,
		proto.CmdCreateSubCtx, proto.CmdSetSubCtx, proto.CmdDestroySubCtx:
		return true
	}
	return false
}

// replay applies the object commands of one submit to tbl and fails on an error.
func replay(t *testing.T, tbl *contextTable, words []uint32) {
	t.Helper()
	for len(words) > 0 {
		cmd, obj, args, rest, err := proto.Next(words)
		if err != nil {
			t.Fatal(err)
		}
		if isObjectCommand(cmd) {
			if err := tbl.objectCommand(cmd, obj, args); err != nil {
				t.Fatalf("%s: %v", proto.CmdName(cmd), err)
			}
		}
		words = rest
	}
}

// recordedCreate returns the words of the CREATE_OBJECT command of obj that makes handle.
func recordedCreate(t *testing.T, path string, obj uint8, handle uint32) []uint32 {
	t.Helper()
	for _, words := range submitWords(t, path) {
		for len(words) > 0 {
			cmd, o, args, rest, err := proto.Next(words)
			if err != nil {
				t.Fatal(err)
			}
			if cmd == proto.CmdCreateObject && o == obj && len(args) > 0 && args[0] == handle {
				return slices.Clone(args)
			}
			words = rest
		}
	}
	t.Fatalf("%s: no CREATE_OBJECT of type %s with handle %d", path, proto.ObjectName(obj), handle)
	return nil
}

// countObjects counts the objects of each type in all sub-contexts.
func countObjects(tbl *contextTable) map[uint8]int {
	counts := make(map[uint8]int)
	for _, sub := range tbl.subs {
		for _, v := range sub.objects {
			counts[objectType(v)]++
		}
	}
	return counts
}

// zeroWords returns n words with handle as the first word and zeros after it.
func zeroWords(n int, handle uint32) []uint32 {
	w := make([]uint32, n)
	w[0] = handle
	return w
}

// veWords returns the words of a VERTEX_ELEMENTS command with n elements of one format.
func veWords(handle uint32, n int, format uint32) []uint32 {
	w := []uint32{handle}
	for range n {
		w = append(w, 0, 0, 0, format)
	}
	return w
}

// shaderWords returns the words of a SHADER command with 32 tokens and no stream output.
func shaderWords(handle, stage, offset uint32, text []uint32) []uint32 {
	return append([]uint32{handle, stage, offset, 32, 0}, text...)
}

// packBytes packs bytes into little-endian words. The last word is padded with zeros.
func packBytes(b []byte) []uint32 {
	w := make([]uint32, (len(b)+3)/4)
	for i, c := range b {
		w[i/4] |= uint32(c) << (8 * (i % 4))
	}
	return w
}

// textBytes returns the first n bytes of the little-endian words.
func textBytes(w []uint32, n int) []byte {
	b := make([]byte, 4*len(w))
	for i, x := range w {
		binary.LittleEndian.PutUint32(b[4*i:], x)
	}
	return b[:n]
}

// createCmd runs a CREATE_OBJECT command of type obj on tbl.
func createCmd(tbl *contextTable, obj uint8, args []uint32) error {
	return tbl.objectCommand(proto.CmdCreateObject, obj, args)
}

// bindCmd runs a BIND_OBJECT command of type obj on tbl.
func bindCmd(tbl *contextTable, obj uint8, handle uint32) error {
	return tbl.objectCommand(proto.CmdBindObject, obj, []uint32{handle})
}

// bindShaderCmd runs a BIND_SHADER command on tbl.
func bindShaderCmd(tbl *contextTable, handle, stage uint32) error {
	return tbl.objectCommand(proto.CmdBindShader, 0, []uint32{handle, stage})
}

// destroyCmd runs a DESTROY_OBJECT command of type obj on tbl.
func destroyCmd(tbl *contextTable, obj uint8, handle uint32) error {
	return tbl.objectCommand(proto.CmdDestroyObject, obj, []uint32{handle})
}

// subCmd runs a sub-context command with one ID on tbl.
func subCmd(tbl *contextTable, cmd uint8, id uint32) error {
	return tbl.objectCommand(cmd, 0, []uint32{id})
}

// mustOK fails the test when err is not nil.
func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// wantError fails the test unless err starts with "virgl: " and contains want.
func wantError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want one with %q", want)
	}
	if !strings.HasPrefix(err.Error(), "virgl: ") || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q, want the prefix virgl: and the text %q", err, want)
	}
}

// shaderAt returns the SHADER object of handle in the current sub-context.
func shaderAt(t *testing.T, tbl *contextTable, handle uint32) *shaderObject {
	t.Helper()
	sh, ok := tbl.cur().objects[handle].(*shaderObject)
	if !ok {
		t.Fatalf("handle %d is not a SHADER object", handle)
	}
	return sh
}

// wantShader fails the test unless handle is a complete shader of the wanted stage.
func wantShader(t *testing.T, tbl *contextTable, handle uint32, vertex bool) {
	t.Helper()
	sh := shaderAt(t, tbl, handle)
	if sh.shader == nil || sh.text != nil || sh.shader.Vertex != vertex {
		t.Fatalf("handle %d: want a complete shader with vertex %v", handle, vertex)
	}
}

// verifyPrefix fails the test unless err starts with "virgl: " or "proto: ".
func verifyPrefix(t *testing.T, err error) {
	t.Helper()
	s := err.Error()
	if !strings.HasPrefix(s, "virgl: ") && !strings.HasPrefix(s, "proto: ") {
		t.Fatalf("error %q lacks the prefix virgl: or proto:", s)
	}
}

// verifyBitFields verifies each field alone, and each field with its neighbors set.
func verifyBitFields[T any](t *testing.T, fields []bitField[T], decode func(uint32) T) {
	t.Helper()
	values := func(v T) map[string]uint32 {
		out := make(map[string]uint32, len(fields))
		for _, f := range fields {
			out[f.name] = f.get(v)
		}
		return out
	}
	for _, f := range fields {
		all := uint32(1)<<f.width - 1
		for _, v := range []uint32{1, 1 << (f.width - 1), all} {
			want := make(map[string]uint32, len(fields))
			for _, g := range fields {
				want[g.name] = 0
			}
			want[f.name] = v
			if got := values(decode(v << f.shift)); !maps.Equal(got, want) {
				t.Errorf("%s set to %d: got %v, want %v", f.name, v, got, want)
			}
		}
		want := make(map[string]uint32, len(fields))
		for _, g := range fields {
			want[g.name] = uint32(1)<<g.width - 1
		}
		want[f.name] = 0
		if got := values(decode(^(all << f.shift))); !maps.Equal(got, want) {
			t.Errorf("%s clear with the neighbors set: got %v, want %v", f.name, got, want)
		}
	}
}

// decodeRasterWord decodes a rasterizer whose first word is word.
func decodeRasterWord(word uint32) rasterizerObject {
	args := make([]uint32, rasterizerWords)
	args[1] = word
	return decodeRasterizer(args)
}

// verifyTriangleBinds verifies the bound objects of the triangle recordings.
func verifyTriangleBinds(t *testing.T, sub *subContext) {
	t.Helper()
	if sub.blend != 5 || sub.rasterizer != 6 || sub.dsa != 4 || sub.vertexElements != 7 {
		t.Fatalf("bound blend %d rasterizer %d dsa %d vertex elements %d, want 5 6 4 7",
			sub.blend, sub.rasterizer, sub.dsa, sub.vertexElements)
	}
	if sub.shaders != [6]uint32{2, 3, 0, 0, 0, 0} {
		t.Fatalf("bound shaders %v, want [2 3 0 0 0 0]", sub.shaders)
	}
}

// verifyTriangleObjects verifies the decoded values of the triangle recordings.
func verifyTriangleObjects(t *testing.T, sub *subContext) {
	t.Helper()
	b, ok := sub.objects[5].(blendObject)
	if !ok || b.logicOp || b.targets[0] != (gpu3d.Blend{WriteMask: 15}) {
		t.Fatalf("blend object %+v, want disabled target 0 with mask 15", sub.objects[5])
	}
	r, ok := sub.objects[6].(rasterizerObject)
	if !ok || r.cullFace != 2 || r.frontCCW || r.scissor || r.clipHalfZ {
		t.Fatalf("rasterizer object %+v, want cull face 2 and no other flag", sub.objects[6])
	}
	if _, ok := sub.objects[4].(dsaObject); !ok {
		t.Fatalf("handle 4 is %T, want dsaObject", sub.objects[4])
	}
	ve, ok := sub.objects[7].(vertexElementsObject)
	wantVE := []vertexElement{{0, 0, 0, gpu3d.FormatRG32F, tgsi.InputFloat}, {0, 0, 1, gpu3d.FormatRGB32F, tgsi.InputFloat}}
	if !ok || !slices.Equal(ve.elements, wantVE) {
		t.Fatalf("vertex elements %+v, want %+v", sub.objects[7], wantVE)
	}
	s, ok := sub.objects[1].(surfaceObject)
	if !ok || s != (surfaceObject{resource: 1, format: 67, level: 0, layers: 0}) {
		t.Fatalf("surface %+v, want resource 1, format 67, level 0", sub.objects[1])
	}
	vs, ok := sub.objects[2].(*shaderObject)
	if !ok || vs.shader == nil || !vs.shader.Vertex {
		t.Fatalf("handle 2 is not a complete vertex shader")
	}
	fs, ok := sub.objects[3].(*shaderObject)
	if !ok || fs.shader == nil || fs.shader.Vertex {
		t.Fatalf("handle 3 is not a complete fragment shader")
	}
}

// verifyLimits fails the test when the table breaks a limit or one of its invariants.
func verifyLimits(t *testing.T, tbl *contextTable) {
	t.Helper()
	verifyCounts(t, tbl)
	if tbl.counts.objects > maxConnObjects || tbl.counts.shaders > maxConnShaders || tbl.counts.text > maxConnShaderText {
		t.Fatalf("connection counts %+v exceed the limits", tbl.counts)
	}
	if len(tbl.subs) > 64 {
		t.Fatalf("%d sub-contexts, the limit is 64", len(tbl.subs))
	}
	if _, ok := tbl.subs[tbl.current]; !ok {
		t.Fatalf("current sub-context %d does not exist", tbl.current)
	}
	for id, sub := range tbl.subs {
		if len(sub.objects) > 4096 {
			t.Fatalf("sub-context %d holds %d objects, the limit is 4096", id, len(sub.objects))
		}
		for handle, v := range sub.objects {
			sh, ok := v.(*shaderObject)
			if !ok {
				continue
			}
			if sh.want > 1<<20 || len(sh.text) > sh.want || (sh.shader != nil && sh.text != nil) {
				t.Fatalf("handle %d: want %d, text %d bytes, complete %v", handle, sh.want, len(sh.text), sh.shader != nil)
			}
		}
		bound := []struct {
			handle uint32
			obj    uint8
		}{
			{sub.blend, proto.ObjectBlend},
			{sub.rasterizer, proto.ObjectRasterizer},
			{sub.dsa, proto.ObjectDSA},
			{sub.vertexElements, proto.ObjectVertexElements},
		}
		for _, b := range bound {
			if b.handle != 0 && objectType(sub.objects[b.handle]) != b.obj {
				t.Fatalf("sub-context %d binds handle %d as the wrong type", id, b.handle)
			}
		}
		for stage, h := range sub.shaders {
			if h == 0 {
				continue
			}
			sh, ok := sub.objects[h].(*shaderObject)
			if !ok || sh.shader == nil || sh.shader.Vertex != (stage == proto.StageVertex) {
				t.Fatalf("sub-context %d binds handle %d to stage %d, which does not fit", id, h, stage)
			}
		}
	}
}

func TestObjectRecordings(t *testing.T) {
	cases := []struct {
		path   string
		counts map[uint8]int
		bound  bool // the triangle recordings bind their objects
	}{
		{"testdata/clear.stream", clearCounts, false},
		{"testdata/triangle.stream", triangleCounts, true},
		{"testdata/limited/clear.stream", clearCounts, false},
		{"testdata/limited/triangle.stream", triangleCounts, true},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			tbl := newContextTable()
			for _, words := range submitWords(t, c.path) {
				replay(t, tbl, words)
			}
			if got := countObjects(tbl); !maps.Equal(got, c.counts) {
				t.Fatalf("object counts %v, want %v", got, c.counts)
			}
			verifyCounts(t, tbl)
			sub := tbl.subs[tbl.current]
			if !c.bound {
				if sub.blend != 0 || sub.rasterizer != 0 || sub.dsa != 0 || sub.vertexElements != 0 || sub.shaders != [6]uint32{} {
					t.Fatalf("clear recording binds objects: %+v", sub.shaders)
				}
				return
			}
			verifyTriangleBinds(t, sub)
			verifyTriangleObjects(t, sub)
		})
	}
}

func TestObjectBlend(t *testing.T) {
	verifyBitFields(t, blendBits, decodeBlendTarget)

	// Target 7 reads the last S2 word, so an index error shows here.
	args := make([]uint32, blendWords)
	args[3+7] = 0x78000000
	b := decodeBlend(args)
	if b.targets[7] != (gpu3d.Blend{WriteMask: 15}) || b.targets[0] != (gpu3d.Blend{}) {
		t.Fatalf("targets 0 and 7: %+v and %+v", b.targets[0], b.targets[7])
	}

	for _, s0 := range []uint32{0, 1, 2, 3, 0xfffffffe} {
		args := make([]uint32, blendWords)
		args[1] = s0
		if b := decodeBlend(args); b.logicOp != (s0&2 != 0) {
			t.Errorf("S0 %#x: logic op %v", s0, b.logicOp)
		}
	}
}

func TestObjectRasterizer(t *testing.T) {
	verifyBitFields(t, rasterBits, decodeRasterWord)

	args := make([]uint32, rasterizerWords)
	for i := range args {
		args[i] = uint32(i) * 0x11
	}
	r := decodeRasterizer(args)
	for i, w := range r.raw {
		if w != args[i+1] {
			t.Errorf("raw[%d] = %#x, want %#x", i, w, args[i+1])
		}
	}
}

func TestObjectVertexElements(t *testing.T) {
	tbl := newContextTable()
	// The divisor and the buffer index differ, so a swap changes the values.
	mustOK(t, createCmd(tbl, proto.ObjectVertexElements, []uint32{7, 3, 5, 9, 31, 4, 6, 7, 30}))
	ve, ok := tbl.cur().objects[7].(vertexElementsObject)
	wantVE := []vertexElement{{3, 5, 9, gpu3d.FormatRGBA32F, tgsi.InputFloat}, {4, 6, 7, gpu3d.FormatRGB32F, tgsi.InputFloat}}
	if !ok || !slices.Equal(ve.elements, wantVE) {
		t.Fatalf("elements %+v, want %+v", tbl.cur().objects[7], wantVE)
	}

	formats := []struct {
		num   uint32
		want  gpu3d.Format
		input tgsi.InputType
	}{
		{28, gpu3d.FormatR32F, tgsi.InputFloat},
		{29, gpu3d.FormatRG32F, tgsi.InputFloat},
		{30, gpu3d.FormatRGB32F, tgsi.InputFloat},
		{31, gpu3d.FormatRGBA32F, tgsi.InputFloat},
		{53, gpu3d.FormatRG16Uint, tgsi.InputUint},
		{67, gpu3d.FormatRGBA8Vertex, tgsi.InputFloat},
	}
	for i, f := range formats {
		h := uint32(20 + i)
		mustOK(t, createCmd(tbl, proto.ObjectVertexElements, []uint32{h, 0, 0, 0, f.num}))
		ve, ok := tbl.cur().objects[h].(vertexElementsObject)
		if !ok || len(ve.elements) != 1 || ve.elements[0].format != f.want || ve.elements[0].input != f.input {
			t.Errorf("format %d: got %+v, want %v with input type %d", f.num, tbl.cur().objects[h], f.want, f.input)
		}
	}

	mustOK(t, createCmd(tbl, proto.ObjectVertexElements, veWords(40, 16, 31)))
	mustOK(t, createCmd(tbl, proto.ObjectVertexElements, []uint32{41}))
	mustOK(t, createCmd(tbl, proto.ObjectVertexElements, []uint32{42, 2047, 0, 15, 31}))
}

func TestObjectShaderParts(t *testing.T) {
	const path = "testdata/triangle.stream"
	vs := recordedCreate(t, path, proto.ObjectShader, 2)
	fs := recordedCreate(t, path, proto.ObjectShader, 3)
	if vs[2] != 0x103 || fs[2] != 0xe0 {
		t.Fatalf("recorded lengths %#x and %#x, want 0x103 and 0xe0", vs[2], fs[2])
	}
	vsText := vs[5:] // 65 words hold the 259 bytes of the text and its zero byte
	fsText := fs[5:]
	const cont = 1 << 31

	t.Run("one part", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText)))
		wantShader(t, tbl, 2, true)
	})
	t.Run("fragment in one part", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(3, 1, fs[2], fsText)))
		wantShader(t, tbl, 3, false)
	})
	t.Run("two parts", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText[:32])))
		if sh := shaderAt(t, tbl, 2); sh.shader != nil || len(sh.text) != 128 {
			t.Fatalf("after the first part: complete %v, %d bytes", sh.shader != nil, len(sh.text))
		}
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|128, vsText[32:])))
		wantShader(t, tbl, 2, true)
	})
	t.Run("three parts", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText[:20])))
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|80, vsText[20:40])))
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|160, vsText[40:])))
		wantShader(t, tbl, 2, true)
	})
	t.Run("continuation at another offset", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText[:32])))
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|0, vsText[32:]))
		wantError(t, err, "handle 2: continuation offset 0, want 128")
		if sh := shaderAt(t, tbl, 2); len(sh.text) != 128 {
			t.Fatalf("the failed part changed the text: %d bytes", len(sh.text))
		}
	})
	t.Run("continuation of another stage", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText[:32])))
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 1, cont|128, vsText[32:]))
		wantError(t, err, "handle 2: continuation stage 1, first part stage 0")
	})
	t.Run("continuation of a complete shader", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText)))
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|0, vsText[:1]))
		wantError(t, err, "handle 2: continuation of a complete shader")
	})
	t.Run("continuation of an unknown handle", func(t *testing.T) {
		tbl := newContextTable()
		err := createCmd(tbl, proto.ObjectShader, shaderWords(9, 0, cont|0, vsText[:1]))
		wantError(t, err, "handle 9: continuation of an unknown handle")
	})
	t.Run("continuation of a blend", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectBlend, zeroWords(blendWords, 9)))
		err := createCmd(tbl, proto.ObjectShader, shaderWords(9, 0, cont|0, vsText[:1]))
		wantError(t, err, "handle 9: continuation of a BLEND object")
	})
	t.Run("first part of a used handle", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText)))
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText))
		wantError(t, err, "handle 2: the handle is already in use")
	})
	t.Run("length 0", func(t *testing.T) {
		tbl := newContextTable()
		wantError(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, 0, vsText)), "handle 2: length 0 is not in 1 to 1048576")
	})
	t.Run("length 1 MiB", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, 1<<20, nil)))
		if sh := shaderAt(t, tbl, 2); sh.shader != nil {
			t.Fatal("an empty first part is complete")
		}
	})
	t.Run("length 1 MiB plus one", func(t *testing.T) {
		tbl := newContextTable()
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, 1<<20+1, nil))
		wantError(t, err, "handle 2: length 1048577 is not in 1 to 1048576")
	})
	t.Run("missing zero byte", func(t *testing.T) {
		tbl := newContextTable()
		b := textBytes(vsText, int(vs[2]))
		b[len(b)-1] = 'A'
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], packBytes(b)))
		wantError(t, err, "handle 2: the text has no zero byte at its end")
		if _, ok := tbl.cur().objects[2]; ok {
			t.Fatal("the failed shader is kept")
		}
	})
	t.Run("zero byte in the middle", func(t *testing.T) {
		tbl := newContextTable()
		b := textBytes(vsText, int(vs[2]))
		b[10] = 0
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], packBytes(b)))
		wantError(t, err, "handle 2: the text has a zero byte before its end")
	})
	t.Run("text does not parse", func(t *testing.T) {
		tbl := newContextTable()
		bad := []byte("NOT A SHADER\x00")
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, uint32(len(bad)), packBytes(bad)))
		wantError(t, err, "handle 2: parse:")
		if _, ok := tbl.cur().objects[2]; ok {
			t.Fatal("the object that does not parse is kept")
		}
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], vsText)))
		wantShader(t, tbl, 2, true)
	})
	t.Run("more words than needed", func(t *testing.T) {
		tbl := newContextTable()
		extra := append(slices.Clone(vsText), 0xdeadbeef)
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, vs[2], extra)))
		wantShader(t, tbl, 2, true)
	})
	t.Run("stream output count 1", func(t *testing.T) {
		tbl := newContextTable()
		args := shaderWords(2, 0, vs[2], vsText)
		args[4] = 1
		wantError(t, createCmd(tbl, proto.ObjectShader, args), "handle 2: stream output count 1, want 0")
	})
	t.Run("stage 2", func(t *testing.T) {
		tbl := newContextTable()
		wantError(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 2, vs[2], vsText)), "handle 2: stage 2 is not vertex or fragment")
	})
	t.Run("stage word differs from the text", func(t *testing.T) {
		tbl := newContextTable()
		err := createCmd(tbl, proto.ObjectShader, shaderWords(2, 1, vs[2], vsText))
		wantError(t, err, "handle 2: stage word 1, the text is stage 0")
		if _, ok := tbl.cur().objects[2]; ok {
			t.Fatal("the shader with a wrong stage is kept")
		}
	})
}

// bindTable returns a table with blends, a DSA, a rasterizer, vertex elements, and shaders.
func bindTable(t *testing.T) *contextTable {
	t.Helper()
	tbl := newContextTable()
	mustOK(t, createCmd(tbl, proto.ObjectBlend, zeroWords(blendWords, 5)))
	mustOK(t, createCmd(tbl, proto.ObjectBlend, zeroWords(blendWords, 6)))
	mustOK(t, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, 4)))
	mustOK(t, createCmd(tbl, proto.ObjectRasterizer, zeroWords(rasterizerWords, 7)))
	mustOK(t, createCmd(tbl, proto.ObjectVertexElements, zeroWords(1, 8)))
	mustOK(t, createCmd(tbl, proto.ObjectShader, recordedCreate(t, "testdata/triangle.stream", proto.ObjectShader, 2)))
	mustOK(t, createCmd(tbl, proto.ObjectShader, recordedCreate(t, "testdata/triangle.stream", proto.ObjectShader, 3)))
	mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(10, 0, 100, nil)))
	return tbl
}

func TestObjectBind(t *testing.T) {
	t.Run("bind and rebind", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindCmd(tbl, proto.ObjectBlend, 5))
		if tbl.cur().blend != 5 {
			t.Fatalf("blend %d, want 5", tbl.cur().blend)
		}
		mustOK(t, bindCmd(tbl, proto.ObjectBlend, 6))
		if tbl.cur().blend != 6 {
			t.Fatalf("blend %d, want 6", tbl.cur().blend)
		}
	})
	t.Run("unbind", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindCmd(tbl, proto.ObjectBlend, 5))
		mustOK(t, bindCmd(tbl, proto.ObjectBlend, 0))
		if tbl.cur().blend != 0 {
			t.Fatalf("blend %d after unbind, want 0", tbl.cur().blend)
		}
	})
	t.Run("wrong type", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindCmd(tbl, proto.ObjectDSA, 5), "BIND_OBJECT DSA handle 5: the handle is a BLEND object")
		if tbl.cur().dsa != 0 {
			t.Fatal("a failed bind changed the bound DSA")
		}
	})
	t.Run("unknown handle", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindCmd(tbl, proto.ObjectBlend, 99), "BIND_OBJECT BLEND handle 99: unknown handle")
	})
	t.Run("type that cannot bind", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindCmd(tbl, proto.ObjectSamplerState, 0), "BIND_OBJECT SAMPLER_STATE handle 0: the type cannot be bound")
	})
	t.Run("two words", func(t *testing.T) {
		tbl := bindTable(t)
		err := tbl.objectCommand(proto.CmdBindObject, proto.ObjectBlend, []uint32{5, 6})
		wantError(t, err, "BIND_OBJECT BLEND handle 5: got 2 words, want 1")
	})
	t.Run("destroy bound object", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindCmd(tbl, proto.ObjectBlend, 6))
		mustOK(t, destroyCmd(tbl, proto.ObjectBlend, 6))
		if tbl.cur().blend != 0 {
			t.Fatalf("blend %d after destroy, want 0", tbl.cur().blend)
		}
	})
	t.Run("destroy unknown handle", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, destroyCmd(tbl, proto.ObjectBlend, 99), "DESTROY_OBJECT BLEND handle 99: unknown handle")
	})
	t.Run("destroy wrong type", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, destroyCmd(tbl, proto.ObjectDSA, 5), "DESTROY_OBJECT DSA handle 5: the handle is a BLEND object")
	})
	t.Run("bind shaders", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindShaderCmd(tbl, 2, 0))
		mustOK(t, bindShaderCmd(tbl, 3, 1))
		if tbl.cur().shaders != [6]uint32{2, 3, 0, 0, 0, 0} {
			t.Fatalf("bound shaders %v", tbl.cur().shaders)
		}
	})
	t.Run("shader of the wrong stage", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 3, 0), "BIND_SHADER handle 3: the shader is stage 1, not 0")
	})
	t.Run("incomplete shader", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 10, 0), "BIND_SHADER handle 10: the shader is not complete")
	})
	t.Run("unknown shader", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 99, 0), "BIND_SHADER handle 99: unknown handle")
	})
	t.Run("blend handle as shader", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 5, 0), "BIND_SHADER handle 5: the handle is a BLEND object")
	})
	t.Run("stage 6", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 2, 6), "BIND_SHADER handle 2: stage 6 is not in 0 to 5")
		wantError(t, bindShaderCmd(tbl, 0, 6), "BIND_SHADER handle 0: stage 6 is not in 0 to 5")
	})
	t.Run("stages 2 to 5 take no shader", func(t *testing.T) {
		tbl := bindTable(t)
		wantError(t, bindShaderCmd(tbl, 2, 2), "BIND_SHADER handle 2: stage 2 takes no shader")
		mustOK(t, bindShaderCmd(tbl, 0, 5))
		if tbl.cur().shaders[5] != 0 {
			t.Fatal("stage 5 bound a shader")
		}
	})
	t.Run("destroy bound shader", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindShaderCmd(tbl, 2, 0))
		mustOK(t, destroyCmd(tbl, proto.ObjectShader, 2))
		if tbl.cur().shaders[0] != 0 {
			t.Fatalf("stage 0 still binds %d", tbl.cur().shaders[0])
		}
	})
	t.Run("bind shader word count", func(t *testing.T) {
		tbl := bindTable(t)
		err := tbl.objectCommand(proto.CmdBindShader, 0, []uint32{2})
		wantError(t, err, "BIND_SHADER handle 2: got 1 words, want 2")
	})
	t.Run("unbinding one shader stage keeps the other", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindShaderCmd(tbl, 2, 0))
		mustOK(t, bindShaderCmd(tbl, 3, 1))

		// Unbinding the fragment stage keeps the vertex stage.
		mustOK(t, bindShaderCmd(tbl, 0, 1))
		if tbl.cur().shaders != [6]uint32{2, 0, 0, 0, 0, 0} {
			t.Fatalf("after unbinding stage 1: shaders %v, want [2 0 0 0 0 0]", tbl.cur().shaders)
		}

		// Rebind the fragment stage, then unbind the vertex stage.
		mustOK(t, bindShaderCmd(tbl, 3, 1))
		mustOK(t, bindShaderCmd(tbl, 0, 0))
		if tbl.cur().shaders != [6]uint32{0, 3, 0, 0, 0, 0} {
			t.Fatalf("after unbinding stage 0: shaders %v, want [0 3 0 0 0 0]", tbl.cur().shaders)
		}
	})
	t.Run("handle 0 at stages 2 to 5 changes nothing", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindShaderCmd(tbl, 2, 0))
		mustOK(t, bindShaderCmd(tbl, 3, 1))
		for stage := uint32(2); stage <= 5; stage++ {
			mustOK(t, bindShaderCmd(tbl, 0, stage))
		}
		if tbl.cur().shaders != [6]uint32{2, 3, 0, 0, 0, 0} {
			t.Fatalf("after handle 0 at stages 2 to 5: shaders %v, want [2 3 0 0 0 0]", tbl.cur().shaders)
		}
	})
	t.Run("destroying the bound fragment shader keeps the vertex shader", func(t *testing.T) {
		tbl := bindTable(t)
		mustOK(t, bindShaderCmd(tbl, 2, 0))
		mustOK(t, bindShaderCmd(tbl, 3, 1))
		mustOK(t, destroyCmd(tbl, proto.ObjectShader, 3))
		if tbl.cur().shaders != [6]uint32{2, 0, 0, 0, 0, 0} {
			t.Fatalf("after destroying the fragment shader: shaders %v, want [2 0 0 0 0 0]", tbl.cur().shaders)
		}
	})
}

func TestObjectSubContext(t *testing.T) {
	t.Run("create and set", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 1))
		mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 1))
		if tbl.current != 1 {
			t.Fatalf("current %d, want 1", tbl.current)
		}
		wantError(t, subCmd(tbl, proto.CmdCreateSubCtx, 1), "sub-context 1: the ID is already in use")
	})
	t.Run("set unknown", func(t *testing.T) {
		tbl := newContextTable()
		wantError(t, subCmd(tbl, proto.CmdSetSubCtx, 99), "sub-context 99: unknown ID")
	})
	t.Run("destroy", func(t *testing.T) {
		tbl := newContextTable()
		wantError(t, subCmd(tbl, proto.CmdDestroySubCtx, 0), "sub-context 0: ID 0 cannot be destroyed")
		wantError(t, subCmd(tbl, proto.CmdDestroySubCtx, 42), "sub-context 42: unknown ID")
	})
	t.Run("destroy the current one", func(t *testing.T) {
		tbl := newContextTable()
		mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 1))
		mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 1))
		mustOK(t, subCmd(tbl, proto.CmdDestroySubCtx, 1))
		if tbl.current != 0 {
			t.Fatalf("current %d after destroy, want 0", tbl.current)
		}
		if _, ok := tbl.subs[1]; ok {
			t.Fatal("sub-context 1 still exists")
		}
	})
	t.Run("limit of 64 sub-contexts", func(t *testing.T) {
		tbl := newContextTable()
		for id := uint32(1); id < 64; id++ {
			mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, id))
		}
		if len(tbl.subs) != 64 {
			t.Fatalf("%d sub-contexts, want 64", len(tbl.subs))
		}
		wantError(t, subCmd(tbl, proto.CmdCreateSubCtx, 64), "sub-context 64: the connection holds 64 sub-contexts, the limit is 64")
	})
	t.Run("word count", func(t *testing.T) {
		tbl := newContextTable()
		err := tbl.objectCommand(proto.CmdCreateSubCtx, 0, []uint32{1, 2})
		wantError(t, err, "CREATE_SUB_CTX handle 1: got 2 words, want 1")
	})
	t.Run("objects are separate", func(t *testing.T) {
		tbl := newContextTable()
		d0 := zeroWords(dsaWords, 4)
		d0[1] = 1
		mustOK(t, createCmd(tbl, proto.ObjectDSA, d0))
		mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 1))
		mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 1))
		d1 := zeroWords(dsaWords, 4)
		d1[1] = 2
		mustOK(t, createCmd(tbl, proto.ObjectDSA, d1))
		mustOK(t, bindCmd(tbl, proto.ObjectDSA, 4))
		sub1 := tbl.subs[1]
		mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 0))
		if tbl.subs[0].dsa != 0 {
			t.Fatal("binding in sub-context 1 changed sub-context 0")
		}
		if sub1.dsa != 4 {
			t.Fatalf("sub-context 1 binds %d, want 4", sub1.dsa)
		}
		if got := tbl.subs[0].objects[4].(dsaObject).raw[0]; got != 1 {
			t.Fatalf("sub-context 0 DSA S0 %d, want 1", got)
		}
		if got := sub1.objects[4].(dsaObject).raw[0]; got != 2 {
			t.Fatalf("sub-context 1 DSA S0 %d, want 2", got)
		}
	})
}

func TestObjectErrors(t *testing.T) {
	cases := []struct {
		name string
		obj  uint8
		args []uint32
		want string // text that the error holds
	}{
		{"handle 0", proto.ObjectDSA, zeroWords(dsaWords, 0), "DSA handle 0: handle 0 is reserved"},
		{"blend 10 words", proto.ObjectBlend, zeroWords(10, 7), "BLEND handle 7: got 10 words, want 11"},
		{"blend 12 words", proto.ObjectBlend, zeroWords(12, 7), "BLEND handle 7: got 12 words, want 11"},
		{"rasterizer 8 words", proto.ObjectRasterizer, zeroWords(8, 7), "RASTERIZER handle 7: got 8 words, want 9"},
		{"rasterizer 10 words", proto.ObjectRasterizer, zeroWords(10, 7), "RASTERIZER handle 7: got 10 words, want 9"},
		{"dsa 4 words", proto.ObjectDSA, zeroWords(4, 7), "DSA handle 7: got 4 words, want 5"},
		{"dsa 6 words", proto.ObjectDSA, zeroWords(6, 7), "DSA handle 7: got 6 words, want 5"},
		{"surface 4 words", proto.ObjectSurface, zeroWords(4, 7), "SURFACE handle 7: got 4 words, want 5"},
		{"surface 6 words", proto.ObjectSurface, zeroWords(6, 7), "SURFACE handle 7: got 6 words, want 5"},
		{"sampler view 5 words", proto.ObjectSamplerView, zeroWords(5, 7), "SAMPLER_VIEW handle 7: got 5 words, want 6"},
		{"sampler view 7 words", proto.ObjectSamplerView, zeroWords(7, 7), "SAMPLER_VIEW handle 7: got 7 words, want 6"},
		{"sampler state 8 words", proto.ObjectSamplerState, zeroWords(8, 7), "SAMPLER_STATE handle 7: got 8 words, want 9"},
		{"sampler state 10 words", proto.ObjectSamplerState, zeroWords(10, 7), "SAMPLER_STATE handle 7: got 10 words, want 9"},
		{"shader 4 words", proto.ObjectShader, zeroWords(4, 7), "SHADER handle 7: got 4 words, want at least 5"},
		{"vertex elements 2 words", proto.ObjectVertexElements, zeroWords(2, 7), "VERTEX_ELEMENTS handle 7: got 2 words"},
		{"vertex elements 3 words", proto.ObjectVertexElements, zeroWords(3, 7), "VERTEX_ELEMENTS handle 7: got 3 words"},
		{"vertex elements 6 words", proto.ObjectVertexElements, zeroWords(6, 7), "VERTEX_ELEMENTS handle 7: got 6 words"},
		{"17 vertex elements", proto.ObjectVertexElements, veWords(7, 17, 31), "VERTEX_ELEMENTS handle 7: got 69 words"},
		{"unknown type 0", 0, zeroWords(5, 7), "handle 7: the object type is not supported"},
		{"unknown type 9", 9, zeroWords(5, 7), "handle 7: the object type is not supported"},
		{"unknown type 10", 10, zeroWords(5, 7), "handle 7: the object type is not supported"},
		{"unknown type 11", 11, zeroWords(5, 7), "handle 7: the object type is not supported"},
		{"unknown type 99", 99, zeroWords(5, 7), "handle 7: the object type is not supported"},
		{"buffer index 16", proto.ObjectVertexElements, []uint32{7, 0, 0, 16, 31}, "VERTEX_ELEMENTS handle 7: element 0 buffer index 16"},
		{"offset 2048", proto.ObjectVertexElements, []uint32{7, 2048, 0, 0, 31}, "VERTEX_ELEMENTS handle 7: element 0 offset 2048"},
		{"unknown vertex format 99", proto.ObjectVertexElements, []uint32{7, 0, 0, 0, 99}, "VERTEX_ELEMENTS handle 7: element 0 format 99"},
		{"vertex format 64", proto.ObjectVertexElements, []uint32{7, 0, 0, 0, 64}, "VERTEX_ELEMENTS handle 7: element 0 format 64"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantError(t, createCmd(newContextTable(), c.obj, c.args), c.want)
		})
	}

	t.Run("duplicate handle keeps the object", func(t *testing.T) {
		tbl := newContextTable()
		d1 := zeroWords(dsaWords, 3)
		d1[1] = 1
		mustOK(t, createCmd(tbl, proto.ObjectDSA, d1))
		d2 := zeroWords(dsaWords, 3)
		d2[1] = 2
		wantError(t, createCmd(tbl, proto.ObjectDSA, d2), "DSA handle 3: the handle is already in use")
		if got := tbl.cur().objects[3].(dsaObject).raw[0]; got != 1 {
			t.Fatalf("the duplicate replaced the object: S0 %d, want 1", got)
		}
	})
	t.Run("object limit of 4096", func(t *testing.T) {
		tbl := newContextTable()
		for h := uint32(1); h <= 4096; h++ {
			mustOK(t, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, h)))
		}
		wantError(t, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, 4097)),
			"DSA handle 4097: the sub-context holds 4096 objects, the limit is 4096")
	})
}

// mib is one mebibyte, for the shader text limits.
const mib = 1 << 20

// recount computes the connection totals from the stored objects alone.
func recount(tbl *contextTable) objectCounts {
	var k objectCounts
	for _, sub := range tbl.subs {
		for _, v := range sub.objects {
			k.objects++
			if sh, ok := v.(*shaderObject); ok {
				k.shaders++
				if sh.shader == nil {
					k.text += sh.want
				}
			}
		}
	}
	return k
}

// verifyCounts fails the test unless the totals of tbl equal a recount of its objects.
func verifyCounts(t *testing.T, tbl *contextTable) {
	t.Helper()
	if got, want := tbl.counts, recount(tbl); got != want {
		t.Fatalf("counts %+v, recount %+v", got, want)
	}
}

// refuse fails the test unless err is the refusal that want names, and the totals still equal a recount.
func refuse(t *testing.T, tbl *contextTable, err error, want string) {
	t.Helper()
	wantError(t, err, want)
	verifyCounts(t, tbl)
}

// fillSub makes sub-context id current and creates n DSA objects with handles 1 to n in it.
func fillSub(t *testing.T, tbl *contextTable, id uint32, n int) {
	t.Helper()
	mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, id))
	for h := uint32(1); h <= uint32(n); h++ {
		mustOK(t, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, h)))
	}
}

// TestObjectLimitsObjects fills 8192 objects over three sub-contexts and checks the connection limit.
func TestObjectLimitsObjects(t *testing.T) {
	tbl := newContextTable()
	mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 1))
	mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 2))
	fillSub(t, tbl, 0, 4000)
	fillSub(t, tbl, 1, 3000)
	fillSub(t, tbl, 2, 1192)
	if tbl.counts.objects != 8192 {
		t.Fatalf("%d objects, want 8192", tbl.counts.objects)
	}
	verifyCounts(t, tbl)

	// The connection is full, so the next object is refused in every sub-context.
	refuse(t, tbl, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, 1193)),
		"DSA handle 1193: the connection holds 8192 objects, the limit is 8192")
	mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 0))
	refuse(t, tbl, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, 4001)),
		"DSA handle 4001: the connection holds 8192 objects, the limit is 8192")

	// One destroy frees one place.
	mustOK(t, destroyCmd(tbl, proto.ObjectDSA, 1))
	verifyCounts(t, tbl)
	mustOK(t, createCmd(tbl, proto.ObjectDSA, zeroWords(dsaWords, 4001)))
	if tbl.counts.objects != 8192 {
		t.Fatalf("%d objects after the destroy and the create, want 8192", tbl.counts.objects)
	}
	verifyCounts(t, tbl)
}

// TestObjectLimitsShaders creates 1024 shaders and checks the shader limit.
func TestObjectLimitsShaders(t *testing.T) {
	tbl := newContextTable()
	for h := uint32(1); h <= 1024; h++ {
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, 1, nil)))
	}
	if want := (objectCounts{objects: 1024, shaders: 1024, text: 1024}); tbl.counts != want {
		t.Fatalf("counts %+v, want %+v", tbl.counts, want)
	}
	refuse(t, tbl, createCmd(tbl, proto.ObjectShader, shaderWords(1025, 0, 1, nil)),
		"SHADER handle 1025: the connection holds 1024 shaders, the limit is 1024")

	// One destroy frees one shader place.
	mustOK(t, destroyCmd(tbl, proto.ObjectShader, 1))
	mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(1025, 0, 1, nil)))
	verifyCounts(t, tbl)
}

// TestObjectLimitsShaderText checks the announced text limit of the incomplete shaders.
func TestObjectLimitsShaderText(t *testing.T) {
	t.Run("16 fit and the 17th is refused", func(t *testing.T) {
		tbl := newContextTable()
		for h := uint32(1); h <= 16; h++ {
			mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, mib, nil)))
		}
		if tbl.counts.text != 16*mib {
			t.Fatalf("announced text %d bytes, want %d", tbl.counts.text, 16*mib)
		}
		refuse(t, tbl, createCmd(tbl, proto.ObjectShader, shaderWords(17, 0, mib, nil)),
			"SHADER handle 17: the incomplete shaders would announce 17825792 bytes, the limit is 16777216")
	})
	t.Run("completing one frees its bytes", func(t *testing.T) {
		const cont = 1 << 31
		vs := recordedCreate(t, "testdata/triangle.stream", proto.ObjectShader, 2)
		text := vs[5:]
		tbl := newContextTable()
		for h := uint32(1); h <= 15; h++ {
			mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, mib, nil)))
		}
		// The 259-byte shader is incomplete after its first 32 words.
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(20, 0, vs[2], text[:32])))
		refuse(t, tbl, createCmd(tbl, proto.ObjectShader, shaderWords(21, 0, mib, nil)),
			"SHADER handle 21: the incomplete shaders would announce 16777475 bytes, the limit is 16777216")

		// Completion gives back its 259 bytes, so one more 1 MiB shader fits.
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(20, 0, cont|128, text[32:])))
		wantShader(t, tbl, 20, true)
		if tbl.counts.text != 15*mib {
			t.Fatalf("announced text %d bytes after completion, want %d", tbl.counts.text, 15*mib)
		}
		verifyCounts(t, tbl)
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(21, 0, mib, nil)))
		refuse(t, tbl, createCmd(tbl, proto.ObjectShader, shaderWords(22, 0, mib, nil)),
			"SHADER handle 22: the incomplete shaders would announce 17825792 bytes, the limit is 16777216")
	})
}

// TestObjectLimitsSubDestroy checks that destroying a sub-context frees all its objects.
func TestObjectLimitsSubDestroy(t *testing.T) {
	tbl := newContextTable()
	mustOK(t, subCmd(tbl, proto.CmdCreateSubCtx, 1))
	fillSub(t, tbl, 1, 100)
	for h := uint32(200); h < 205; h++ {
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, mib, nil)))
	}
	if want := (objectCounts{objects: 105, shaders: 5, text: 5 * mib}); tbl.counts != want {
		t.Fatalf("counts %+v, want %+v", tbl.counts, want)
	}
	mustOK(t, subCmd(tbl, proto.CmdSetSubCtx, 0))
	mustOK(t, subCmd(tbl, proto.CmdDestroySubCtx, 1))
	if tbl.counts != (objectCounts{}) {
		t.Fatalf("counts %+v after the destroy, want none", tbl.counts)
	}
	verifyCounts(t, tbl)

	// The freed text holds 16 new 1 MiB shaders in sub-context 0.
	for h := uint32(1); h <= 16; h++ {
		mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, mib, nil)))
	}
	refuse(t, tbl, createCmd(tbl, proto.ObjectShader, shaderWords(17, 0, mib, nil)),
		"SHADER handle 17: the incomplete shaders would announce 17825792 bytes, the limit is 16777216")
}

// TestObjectLimitsParseError checks that a text that does not parse frees all its counts.
func TestObjectLimitsParseError(t *testing.T) {
	const cont = 1 << 31
	tbl := newContextTable()
	mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(1, 0, mib, nil)))
	before := tbl.counts
	bad := []byte("NOT A SHADER\x00")

	// The text is complete in the second part, which does not parse.
	mustOK(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, uint32(len(bad)), packBytes(bad[:8]))))
	if got := tbl.counts.text; got != before.text+len(bad) {
		t.Fatalf("announced text %d bytes, want %d", got, before.text+len(bad))
	}
	verifyCounts(t, tbl)
	wantError(t, createCmd(tbl, proto.ObjectShader, shaderWords(2, 0, cont|8, packBytes(bad[8:]))), "handle 2: parse:")
	if tbl.counts != before {
		t.Fatalf("counts %+v after the parse error, want %+v", tbl.counts, before)
	}
	verifyCounts(t, tbl)

	// A single part that does not parse frees its bytes too.
	wantError(t, createCmd(tbl, proto.ObjectShader, shaderWords(3, 0, uint32(len(bad)), packBytes(bad))), "handle 3: parse:")
	if tbl.counts != before {
		t.Fatalf("counts %+v after the second parse error, want %+v", tbl.counts, before)
	}
	verifyCounts(t, tbl)
}

// randomHandles is the handle range of the random sequence. A small range makes collisions likely.
const randomHandles = 200

// randomTypes lists the object types that the random sequence creates.
var randomTypes = []uint8{
	proto.ObjectBlend, proto.ObjectRasterizer, proto.ObjectDSA, proto.ObjectVertexElements,
	proto.ObjectSurface, proto.ObjectSamplerView, proto.ObjectSamplerState,
}

// bindTypes lists the object types that BIND_OBJECT binds.
var bindTypes = []uint8{proto.ObjectBlend, proto.ObjectRasterizer, proto.ObjectDSA, proto.ObjectVertexElements}

// randomHandle returns a handle of the random sequence.
func randomHandle(rng *rand.Rand) uint32 {
	return uint32(1 + rng.IntN(randomHandles))
}

// randomObjectWords returns the words of a CREATE_OBJECT command with random state words.
func randomObjectWords(rng *rand.Rand, obj uint8, handle uint32) []uint32 {
	if obj == proto.ObjectVertexElements {
		formats := []uint32{28, 29, 30, 31, 67}
		w := []uint32{handle}
		for range rng.IntN(4) {
			w = append(w, uint32(rng.IntN(2100)), uint32(rng.IntN(3)), uint32(rng.IntN(18)), formats[rng.IntN(len(formats))])
		}
		return w
	}
	sizes := map[uint8]int{
		proto.ObjectBlend:        blendWords,
		proto.ObjectRasterizer:   rasterizerWords,
		proto.ObjectDSA:          dsaWords,
		proto.ObjectSurface:      surfaceWords,
		proto.ObjectSamplerView:  samplerViewWords,
		proto.ObjectSamplerState: samplerStateWords,
	}
	w := make([]uint32, sizes[obj])
	for i := 1; i < len(w); i++ {
		w[i] = rng.Uint32()
	}
	w[0] = handle
	return w
}

// randomShader creates a complete shader, a first part, an incomplete shader, or a text that does not parse.
func randomShader(tbl *contextTable, rng *rand.Rand, text []uint32) error {
	h := randomHandle(rng)
	switch rng.IntN(8) {
	case 0:
		return createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, 259, text))
	case 1, 2:
		return createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, 259, text[:1+rng.IntN(len(text))]))
	case 3, 4, 5, 6:
		length := []uint32{mib, mib, mib / 2, mib + 1, 0}[rng.IntN(5)]
		return createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, length, nil))
	}
	words := []uint32{rng.Uint32(), rng.Uint32(), rng.Uint32()}
	return createCmd(tbl, proto.ObjectShader, shaderWords(h, 0, 12, words))
}

// randomContinuation sends the next part to an incomplete shader of the current sub-context.
func randomContinuation(tbl *contextTable, rng *rand.Rand, text []uint32) error {
	var open []uint32
	for h, v := range tbl.cur().objects {
		if sh, ok := v.(*shaderObject); ok && sh.shader == nil {
			open = append(open, h)
		}
	}
	if len(open) == 0 {
		return nil
	}
	slices.Sort(open)
	h := open[rng.IntN(len(open))]
	sh := tbl.cur().objects[h].(*shaderObject)
	have := len(sh.text)
	var words []uint32
	if sh.want == 259 && have%4 == 0 {
		words = text[have/4:]
	} else {
		words = make([]uint32, 1+rng.IntN(64))
		for i := range words {
			words[i] = rng.Uint32()
		}
	}
	return createCmd(tbl, proto.ObjectShader, shaderWords(h, sh.stage, uint32(have)|1<<31, words))
}

// randomStep applies one random command to tbl and returns its error.
func randomStep(tbl *contextTable, rng *rand.Rand, text []uint32) error {
	switch r := rng.IntN(100); {
	case r < 20:
		obj := randomTypes[rng.IntN(len(randomTypes))]
		return createCmd(tbl, obj, randomObjectWords(rng, obj, randomHandle(rng)))
	case r < 45:
		return randomShader(tbl, rng, text)
	case r < 55:
		return randomContinuation(tbl, rng, text)
	case r < 65:
		h := randomHandle(rng)
		obj := randomTypes[rng.IntN(len(randomTypes))]
		if v, ok := tbl.cur().objects[h]; ok && rng.IntN(5) != 0 {
			obj = objectType(v)
		}
		return destroyCmd(tbl, obj, h)
	case r < 72:
		return bindCmd(tbl, bindTypes[rng.IntN(len(bindTypes))], uint32(rng.IntN(randomHandles+1)))
	case r < 76:
		return bindShaderCmd(tbl, uint32(rng.IntN(randomHandles+1)), uint32(rng.IntN(6)))
	case r < 84:
		return subCmd(tbl, proto.CmdCreateSubCtx, uint32(rng.IntN(71)))
	case r < 92:
		return subCmd(tbl, proto.CmdSetSubCtx, uint32(rng.IntN(71)))
	default:
		return subCmd(tbl, proto.CmdDestroySubCtx, uint32(rng.IntN(71)))
	}
}

// TestObjectLimitsRandom runs 2000 random commands with a fixed seed and checks the totals after each one.
func TestObjectLimitsRandom(t *testing.T) {
	text := recordedCreate(t, "testdata/triangle.stream", proto.ObjectShader, 2)[5:]
	rng := rand.New(rand.NewPCG(1, 2))
	tbl := newContextTable()
	textRefusals := 0
	for step := range 2000 {
		err := randomStep(tbl, rng, text)
		if err != nil {
			verifyPrefix(t, err)
			if strings.Contains(err.Error(), "would announce") {
				textRefusals++
			}
		}
		if got, want := tbl.counts, recount(tbl); got != want {
			t.Fatalf("step %d: counts %+v, recount %+v, last error %v", step, got, want, err)
		}
	}
	if textRefusals == 0 {
		t.Fatal("the random sequence never reached the text limit")
	}
	verifyLimits(t, tbl)
}

func FuzzObject(f *testing.F) {
	for _, path := range objectRecordings {
		for _, words := range submitWords(f, path) {
			f.Add(textBytes(words, 4*len(words)))
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		tbl := newContextTable()
		words := make([]uint32, len(data)/4)
		for i := range words {
			words[i] = binary.LittleEndian.Uint32(data[4*i:])
		}
		for len(words) > 0 {
			cmd, obj, args, rest, err := proto.Next(words)
			if err != nil {
				verifyPrefix(t, err)
				break
			}
			if isObjectCommand(cmd) {
				if err := tbl.objectCommand(cmd, obj, args); err != nil {
					verifyPrefix(t, err)
				}
			}
			words = rest
		}
		verifyLimits(t, tbl)
	})
}
