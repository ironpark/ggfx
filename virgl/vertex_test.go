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
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Paths of the recordings of the vertex scenes.
const (
	limitedVformats   = "testdata/limited/vformats.stream"
	limitedConstattr  = "testdata/limited/constattr.stream"
	limitedUshort2    = "testdata/limited/ushort2.stream"
	limitedInstanced  = "testdata/limited/instanced.stream"
	limitedLines      = "testdata/limited/lines.stream"
	limitedPointcoord = "testdata/limited/pointcoord.stream"
)

// recordedFormats is the format of element 1 of each VERTEX_ELEMENTS object of vformats.stream. The
// GL forms are in the order of the README of testdata/limited. That order is GL_SHORT,
// GL_UNSIGNED_SHORT, GL_BYTE, and GL_UNSIGNED_BYTE. Each has 2 and 4 components, not normalized and
// normalized.
var recordedFormats = []uint32{61, 57, 63, 59, 53, 49, 55, 51, 83, 85, 70, 72, 75, 77, 65, 67}

// instancedDraw returns a draw without indexes of count vertices and n instances.
func instancedDraw(count, n uint32) []uint32 {
	return drawCmd(0, count, 4, 0, n, 0, 0, 0, 0, 0, 0, 0)
}

// recordedElements returns the elements of each CREATE_OBJECT of VERTEX_ELEMENTS of the recording at path.
func recordedElements(t *testing.T, path string) [][][4]uint32 {
	t.Helper()
	var out [][][4]uint32
	for _, words := range submitWords(t, path) {
		for len(words) > 0 {
			cmd, obj, args, rest, err := proto.Next(words)
			if err != nil {
				t.Fatal(err)
			}
			if cmd == proto.CmdCreateObject && obj == proto.ObjectVertexElements {
				var elems [][4]uint32
				for w := args[1:]; len(w) >= 4; w = w[4:] {
					elems = append(elems, [4]uint32(w[:4]))
				}
				out = append(out, elems)
			}
			words = rest
		}
	}
	return out
}

// TestVertexFormatsRecorded reads the format of element 1 of each object of vformats.stream. The decoder
// draws format 53, the 2 unsigned shorts that are not normalized, and format 67. It refuses each other
// format of the recording.
func TestVertexFormatsRecorded(t *testing.T) {
	objs := recordedElements(t, limitedVformats)
	var got []uint32
	for i, elems := range objs {
		if len(elems) != 2 || elems[0] != [4]uint32{0, 0, 0, proto.FormatR32G32Float} {
			t.Fatalf("object %d: elements %v, want the position and one attribute", i, elems)
		}
		if elems[1][0] != 0 || elems[1][1] != 0 || elems[1][2] != 1 {
			t.Errorf("object %d: element 1 offset %d divisor %d buffer %d, want 0 0 1", i, elems[1][0], elems[1][1], elems[1][2])
		}
		got = append(got, elems[1][3])
	}
	if !slices.Equal(got, recordedFormats) {
		t.Fatalf("formats %v, want %v", got, recordedFormats)
	}
	for _, f := range recordedFormats {
		in, ok := vertexFormat(f)
		switch f {
		case proto.FormatR16G16Uscaled:
			if !ok || in != (vertexInput{gpu3d.FormatRG16Uint, tgsi.InputUint}) {
				t.Errorf("format %d: %+v %t, want two unsigned integers that the shader converts", f, in, ok)
			}
		case proto.FormatR8G8B8A8Unorm:
			if !ok || in.format != gpu3d.FormatRGBA8Vertex {
				t.Errorf("format %d: %+v %t, want four normalized bytes", f, in, ok)
			}
		default:
			if ok {
				t.Errorf("format %d: %+v, want a refusal", f, in)
			}
		}
	}
}

// TestVertexScenesRecorded verifies the facts of the README of testdata/limited. Element offsets are 0.
// A constant attribute has the stride 0 and the divisor 0. The instanced draws have the divisors 1 and
// 2, the instance counts 4, 1, 1, 2, and 4, and the start instance 0.
func TestVertexScenesRecorded(t *testing.T) {
	for _, path := range []string{limitedVformats, limitedConstattr, limitedUshort2, limitedInstanced, limitedLines, limitedPointcoord} {
		for i, elems := range recordedElements(t, path) {
			for j, e := range elems {
				if e[0] != 0 {
					t.Errorf("%s: object %d element %d offset %d, want 0", path, i, j, e[0])
				}
			}
		}
	}
	var strides []uint32
	for _, vb := range recordedCommands(t, limitedConstattr, proto.CmdSetVertexBuffers) {
		strides = append(strides, vb[vertexBindWords])
	}
	if !slices.Equal(strides, []uint32{0, 0}) {
		t.Errorf("constattr.stream: strides of buffer 1 %v, want 0 0", strides)
	}
	var divisors []uint32
	for _, elems := range recordedElements(t, limitedInstanced) {
		for _, e := range elems {
			divisors = append(divisors, e[1])
		}
	}
	if !slices.Equal(divisors, []uint32{0, 1, 1, 0, 1, 2}) {
		t.Errorf("instanced.stream: divisors %v, want 0 1 1 0 1 2", divisors)
	}
	var counts, starts []uint32
	for _, draw := range recordedCommands(t, limitedInstanced, proto.CmdDrawVBO) {
		counts = append(counts, draw[4])
		starts = append(starts, draw[6])
	}
	if !slices.Equal(counts, []uint32{4, 1, 1, 2, 4}) || !slices.Equal(starts, make([]uint32, 5)) {
		t.Errorf("instanced.stream: instance counts %v and start instances %v, want 4 1 1 2 4 and 0", counts, starts)
	}
}

// TestDrawDivisor gives the attribute of each element its divisor and the draw its instance count. A
// divisor above the instance limit reads element 0 for each instance, as the limit does.
func TestDrawDivisor(t *testing.T) {
	cases := []struct {
		name      string
		divisor   uint32
		instances uint32
		want      int // the divisor of the attribute
		wantN     int // the instances of the draw
	}{
		{"one", 1, 4, 1, 4},
		{"two", 2, 4, 2, 4},
		{"one instance", 1, 1, 1, 1},
		{"zero instances", 1, 0, 1, 1},
		{"largest", 0xffffffff, 2, 65536, 2},
		{"most instances", 1, 65536, 1, 65536},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{24, 0, 2}, [3]uint32{16, 0, 2}),
				elementsOf(vertexElementsCmd(15,
					[4]uint32{0, 0, 0, proto.FormatR32G32Float},
					[4]uint32{0, c.divisor, 1, proto.FormatR32G32B32A32Float})),
				instancedDraw(3, c.instances)))
			wantCounts(t, dev, 1, 1)
			attrs := dev.descs[0].Attributes
			if len(attrs) != 2 || attrs[0].Divisor != 0 || attrs[1].Divisor != c.want {
				t.Fatalf("attributes %+v, want divisors 0 and %d", attrs, c.want)
			}
			if got := dev.draws[0].Instances; got != c.wantN {
				t.Fatalf("instances %d, want %d", got, c.wantN)
			}
		})
	}
}

// TestDrawPlainInstances gives a draw without a divisor one instance.
func TestDrawPlainInstances(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	if got := dev.draws[0].Instances; got != 1 {
		t.Fatalf("instances %d, want 1", got)
	}
}

// TestDrawInstanceRefusals refuses each draw that the decoder cannot run, with the reason, before the
// device. The decoder continues: the draw of the fixture runs after each refusal.
func TestDrawInstanceRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup []uint32
		draw  []uint32
		text  string
	}{
		{"instance count above the limit", nil, instancedDraw(3, 65537), "instance count 65537 is above 65536"},
		{"start instance", nil, drawCmd(0, 3, 4, 0, 4, 0, 1, 0, 0, 0, 0, 0), "start instance 1, want 0"},
		{"vertices of the instances", nil, instancedDraw(1<<20, 2),
			"count 1048576 times instance count 2 is 2097152, above 1048576"},
		{"two divisors of one buffer", elementsOf(vertexElementsCmd(15,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 1, 0, proto.FormatR32G32B32A32Float})), instancedDraw(3, 2),
			"pipeline: gpu3d: Attribute.Divisor 1 of slot 1 differs from the divisor 0 of another attribute of buffer 0"},
		{"input without an element", elementsOf(vertexElementsCmd(15,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float})), plainDraw(3),
			"the vertex shader reads IN[1], and the vertex elements object has 1 element"},
		{"point coordinate", flat(cmdWords(proto.CmdCreateObject, proto.ObjectRasterizer, 20, 0, 0, 1<<8, 0, 0, 0, 0, 0),
			bindObjCmd(proto.ObjectRasterizer, 20)), drawCmd(0, 3, drawPoints, 0, 1, 0, 0, 0, 0, 0, 0, 0),
			"point sprite coordinate 0x100 is not supported"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			if c.setup != nil {
				mustSubmit(t, dec, c.setup)
			}
			wantCommandErr(t, dec.Submit(c.draw), 0, "DRAW_VBO", c.text)
			wantCounts(t, dev, 0, 0)
			mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectVertexElements, 5), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
		})
	}
}

// TestVerifyInputsRange refuses a range declaration with too few elements. IN[0..2] needs three
// elements, so two elements give the reason with IN[2], and three elements pass.
func TestVerifyInputsRange(t *testing.T) {
	vs, err := tgsi.Parse("VERT\nDCL IN[0..2]\nDCL OUT[0], POSITION\n0: MOV OUT[0], IN[0]\n1: END")
	if err != nil {
		t.Fatal(err)
	}
	want := "the vertex shader reads IN[2], and the vertex elements object has 2 elements"
	if err := verifyInputs(vs, 2); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("verifyInputs with 2 elements: %v, want the text %q", err, want)
	}
	if err := verifyInputs(vs, 3); err != nil {
		t.Errorf("verifyInputs with 3 elements: %v, want nil", err)
	}
}

// TestDrawInstancedSubmitLimit counts each instance of a draw toward the vertex limit of the submit.
// Sixteen draws of 4096 vertices and 256 instances reach the limit, and a seventeenth passes it.
func TestDrawInstancedSubmitLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	var full []uint32
	for range 16 {
		full = append(full, instancedDraw(4096, 256)...)
	}
	mustSubmit(t, dec, full)
	wantCounts(t, dev, 1, 16)
	err := dec.Submit(flat(full, instancedDraw(4096, 256)))
	wantCommandErr(t, err, 16, "DRAW_VBO", "submit has 17825792 vertices, the limit is 16777216")
}

// TestDrawShaderKeyFormats draws one shader pair with the float color of the fixture and with the
// unsigned integers of format 53. Each format gets its own pipeline and its own vertex shader text.
// The first elements object then finds its pipeline in the cache.
func TestDrawShaderKeyFormats(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{24, 0, 2}, [3]uint32{4, 0, 2}),
		elementsOf(vertexElementsCmd(15,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{0, 0, 1, proto.FormatR16G16Uscaled})),
		plainDraw(3)))
	wantCounts(t, dev, 2, 2)
	fdesc, udesc := dev.descs[0], dev.descs[1]
	if fdesc.VertexSource == udesc.VertexSource {
		t.Fatal("the vertex shaders of the two formats have one text")
	}
	if strings.Contains(fdesc.VertexSource, "in1u") || !strings.Contains(udesc.VertexSource, "in1u") {
		t.Errorf("only the vertex shader of format 53 must read the integers of in1u")
	}
	if udesc.Attributes[1].Format != gpu3d.FormatRG16Uint {
		t.Errorf("attribute 1 format %d, want %d", udesc.Attributes[1].Format, gpu3d.FormatRG16Uint)
	}
	mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{24, 0, 2}), bindObjCmd(proto.ObjectVertexElements, 5), plainDraw(3)))
	wantCounts(t, dev, 2, 3)
}

// TestDrawElementOffset keeps the offset of each element in its attribute.
func TestDrawElementOffset(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(
		elementsOf(vertexElementsCmd(15,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR16G16Uscaled})),
		plainDraw(3)))
	attrs := dev.descs[0].Attributes
	if len(attrs) != 2 || attrs[0].Offset != 0 || attrs[1].Offset != 8 {
		t.Fatalf("attributes %+v, want the offsets 0 and 8", attrs)
	}
}

// TestLinesRecorded reads the mode of each draw of lines.stream. The scene draws points, lines, line
// strips, a line loop, a triangle strip, and a triangle fan. The Mesa driver converts each of them to a
// mode of prim_mask, and it gives each strip, loop, and fan an index list. The decoder accepts each mode.
func TestLinesRecorded(t *testing.T) {
	type draw struct{ mode, indexed, count uint32 }
	want := []draw{
		{drawLines, 0, 4}, {drawLines, 0, 4}, {drawLines, 0, 4}, {drawLines, 0, 2}, // GL_LINES
		{drawLines, 1, 6}, {drawLines, 1, 8}, // GL_LINE_STRIP and GL_LINE_LOOP
		{drawLines, 1, 2}, {drawLines, 1, 4}, // GL_LINES and GL_LINE_STRIP with indexes
		{drawPoints, 0, 4}, {drawPoints, 1, 2}, // GL_POINTS without and with indexes
		{drawLines, 0, 2}, {drawPoints, 0, 1}, // GL_LINES and GL_POINTS with both faces culled
		{drawTriangles, 1, 6}, {drawTriangles, 1, 6}, // GL_TRIANGLE_STRIP and GL_TRIANGLE_FAN
	}
	var got []draw
	for _, args := range recordedCommands(t, limitedLines, proto.CmdDrawVBO) {
		got = append(got, draw{mode: args[2], indexed: args[3], count: args[1]})
		if primMask&(1<<args[2]) == 0 {
			t.Errorf("draw %d: mode %d is not in prim_mask %#x", len(got)-1, args[2], primMask)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("draws %v, want %v", got, want)
	}
}

// TestPointcoordRecorded reads the RASTERIZER objects of pointcoord.stream. The object of the program that
// reads gl_PointCoord has the bit 8 in word 3, with the handle as word 0. The other object has 0 there.
func TestPointcoordRecorded(t *testing.T) {
	created := createdObjects(t, limitedPointcoord, proto.ObjectRasterizer)
	want := map[uint32]uint32{0x6: 0, 0xa: 0x100}
	got := map[uint32]uint32{}
	for handle, args := range created {
		got[handle] = decodeRasterizer(args).raw[rsWordSprite]
	}
	if !maps.Equal(got, want) {
		t.Errorf("sprite words %#x, want %#x", got, want)
	}
}
