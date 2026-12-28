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
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// limitedDir holds the recordings made with the capability set of this server.
const limitedDir = "testdata/limited"

// Bit patterns of the float32 values of the capability set.
const (
	bits1  = 0x3f800000 // float32 1.0
	bits16 = 0x41800000 // float32 16.0
)

// capsField is one word of a capability set: its byte offset and its value.
type capsField struct {
	name string
	off  int
	want uint32
}

// capsScalars lists each word of Caps("ggfx") that is not a format mask and not the renderer.
// The offsets are byte offsets in virgl_caps_v1 and virgl_caps_v2 of virgl_hw.h.
var capsScalars = []capsField{
	{"max_version", 0, 1},
	{"bset", 260, 0x80}, // bit 7 blend_eq_sep only; bit 15 fragment_coord_conventions is 0
	{"glsl_level", 264, 130},
	{"max_texture_array_layers", 268, 1},
	{"max_render_targets", 280, 1},
	{"prim_mask", 288, 1<<0 | 1<<1 | 1<<4}, // points, lines, and triangles
	{"max_viewports", 300, 1},
	{"min_aliased_point_size", 308, bits1},
	{"max_aliased_point_size", 312, bits1},
	{"min_smooth_point_size", 316, bits1},
	{"max_smooth_point_size", 320, bits1},
	{"min_aliased_line_width", 324, bits1},
	{"max_aliased_line_width", 328, bits1},
	{"min_smooth_line_width", 332, bits1},
	{"max_smooth_line_width", 336, bits1},
	{"max_texture_lod_bias", 340, bits16},
	{"max_vertex_outputs", 352, 16},
	{"max_vertex_attribs", 356, 16},
	{"texture_buffer_offset_alignment", 380, 256},
	{"uniform_buffer_offset_alignment", 384, 256},
	{"shader_buffer_offset_alignment", 388, 32},
	{"max_texture_2d_size", 484, 8192},
	{"max_texture_3d_size", 488, 1},
	{"max_texture_cube_size", 492, 1},
	{"host_feature_check_version", 556, 5},
	{"max_texture_samplers", 764, 16},
	{"max_const_buffer_size[vertex]", 832, 65520},
	{"max_const_buffer_size[fragment]", 836, 65536},
}

// capsWord returns the little-endian word at byte offset off of a capability set.
func capsWord(t *testing.T, b []byte, off int) uint32 {
	t.Helper()
	if off < 0 || off+4 > len(b) {
		t.Fatalf("offset %d is outside the %d bytes of the set", off, len(b))
	}
	return binary.LittleEndian.Uint32(b[off:])
}

// maskFormats returns the format numbers whose bits are set in the mask at byte offset off.
func maskFormats(t *testing.T, b []byte, off int) []uint32 {
	t.Helper()
	var out []uint32
	for f := uint32(0); f < 512; f++ {
		if capsWord(t, b, off+4*int(f/32))&(1<<(f%32)) != 0 {
			out = append(out, f)
		}
	}
	return out
}

// capsCovered reports whether the word at byte offset off is a table field, a format mask, or the renderer.
func capsCovered(off int) bool {
	if off >= 4 && off < 260 { // the four format masks
		return true
	}
	if off >= 696 && off < 760 { // the renderer
		return true
	}
	for _, f := range capsScalars {
		if f.off == off {
			return true
		}
	}
	return false
}

// recordedReply returns the reply of the server to the first request with the ID id in a recording.
// The reply includes its 8-byte header.
func recordedReply(t *testing.T, path string, id uint32) []byte {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(msgs); i++ {
		m := msgs[i]
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != id {
			continue
		}
		if !msgs[i+1].Server {
			t.Fatalf("%s: request %d has no reply", path, id)
		}
		return msgs[i+1].Data
	}
	t.Fatalf("%s: no request %d", path, id)
	return nil
}

func TestCapsLengths(t *testing.T) {
	v1, v2 := Caps("ggfx")
	if len(v1) != 308 {
		t.Errorf("v1 has %d bytes, want 308", len(v1))
	}
	if len(v2) != 1384 {
		t.Errorf("v2 has %d bytes, want 1384", len(v2))
	}
}

func TestCapsV2StartsWithV1(t *testing.T) {
	v1, v2 := Caps("ggfx")
	if len(v2) < len(v1) || !bytes.Equal(v2[:len(v1)], v1) {
		t.Error("v2 does not start with v1")
	}
}

func TestCapsFieldValues(t *testing.T) {
	_, v2 := Caps("ggfx")
	for _, f := range capsScalars {
		if got := capsWord(t, v2, f.off); got != f.want {
			t.Errorf("%s at offset %d = %#x, want %#x", f.name, f.off, got, f.want)
		}
	}
}

func TestCapsZeroElsewhere(t *testing.T) {
	_, v2 := Caps("ggfx")
	for off := 0; off+4 <= len(v2); off += 4 {
		if capsCovered(off) {
			continue
		}
		if got := capsWord(t, v2, off); got != 0 {
			t.Errorf("word at offset %d = %#x, want 0", off, got)
		}
	}
}

func TestCapsMaskBits(t *testing.T) {
	_, v2 := Caps("ggfx")
	tests := []struct {
		name string
		off  int
		want []uint32
	}{
		{"sampler", 4, []uint32{1, 2, 20, 64, 67, 94, 134}},
		{"render", 68, []uint32{1, 2, 67, 134}},
		{"depthstencil", 132, []uint32{20}},
		{"vertexbuffer", 196, []uint32{28, 29, 30, 31, 53, 67}},
	}
	for _, tt := range tests {
		if got := maskFormats(t, v2, tt.off); !slices.Equal(got, tt.want) {
			t.Errorf("%s mask holds formats %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestCapsMasksAccepted uses each format of each mask in the way that the mask claims. A guest picks a
// format from these masks, so the decoder must accept each format for its use:
//   - a sampler format: a texture with the sampler view bind and a sampler view in a draw;
//   - a render format: a color surface in a draw;
//   - a depth and stencil format: a depth surface in a draw with the depth test on;
//   - a vertex buffer format: a vertex element in a draw.
//
// A texture of a depth format also has the depth and stencil bind, as Mesa makes it.
func TestCapsMasksAccepted(t *testing.T) {
	_, v2 := Caps("ggfx")
	for _, f := range maskFormats(t, v2, 4) {
		t.Run(fmt.Sprintf("sampler %d", f), func(t *testing.T) {
			dec, dev := newTextureFixture(t)
			args := texArgs(20, f, 4, 4)
			args.Bind = proto.BindSamplerView
			if isDepthFormat(f) {
				args.Bind |= proto.BindDepthStencil
			}
			mustCreateTexture(t, dec, dev.fakeDevice, args)
			mustSubmit(t, dec, flat(samplerViewCmd(21, 20, f, identitySwizzleWord), setViewsCmd(1, 0, 21), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
			if n := len(dev.draws[0].FSTextures); n != 1 {
				t.Fatalf("%d fragment textures, want 1", n)
			}
			if got, want := texName(t, dev.draws[0].FSTextures[0].Texture), fmt.Sprintf("texture%d", dev.textures); got != want {
				t.Errorf("fragment texture %s, want %s", got, want)
			}
		})
	}
	for _, f := range maskFormats(t, v2, 68) {
		t.Run(fmt.Sprintf("render %d", f), func(t *testing.T) {
			dec, dev := newDrawFixture(t, "color")
			mustCreateTexture(t, dec, dev.fakeDevice, texArgs(20, f, 64, 64))
			mustSubmit(t, dec, flat(surfaceCmd(21, 20, f), framebufferCmd(0, 21), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
			if got, want := texName(t, dev.draws[0].Target), fmt.Sprintf("texture%d", dev.textures); got != want {
				t.Errorf("target %s, want %s", got, want)
			}
		})
	}
	for _, f := range maskFormats(t, v2, 132) {
		t.Run(fmt.Sprintf("depthstencil %d", f), func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			args := texArgs(20, f, 64, 64)
			args.Bind = proto.BindDepthStencil
			mustCreateTexture(t, dec, dev.fakeDevice, args)
			mustSubmit(t, dec, flat(surfaceCmd(21, 20, f), framebufferCmd(21, 1),
				dsaCmd(22, dsaDepthLessWrite, 0), bindObjCmd(proto.ObjectDSA, 22), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
			if tex := dev.draws[0].DepthTarget; tex == nil || texName(t, tex) != fmt.Sprintf("texture%d", dev.textures) {
				t.Errorf("depth target %v, want texture%d", tex, dev.textures)
			}
		})
	}
	for _, f := range maskFormats(t, v2, 196) {
		t.Run(fmt.Sprintf("vertexbuffer %d", f), func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, flat(vertexElementsCmd(20,
				[4]uint32{0, 0, 0, proto.FormatR32G32Float},
				[4]uint32{8, 0, 0, f}),
				bindObjCmd(proto.ObjectVertexElements, 20), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
		})
	}
}

// TestCapsTextureTargets compares the largest size of each texture target in the set with the targets that
// CreateResource accepts. A target that the decoder refuses has the size 1, because Mesa replaces the size 0
// with a default of its own. Mesa 25.0.7 sent the 3D request and the cube request to a server whose set has the
// sizes 256 and 4096.
func TestCapsTextureTargets(t *testing.T) {
	_, v2 := Caps("ggfx")
	const bind = proto.BindRenderTarget | proto.BindSamplerView
	tests := []struct {
		name string
		off  int // byte offset of the largest size in the set
		args vtest.ResourceArgs
	}{
		{"2D", 484, vtest.ResourceArgs{Handle: 1, Target: 2, Format: 67, Bind: bind, Width: 64, Height: 64, Depth: 1, ArraySize: 1}},
		{"3D", 488, vtest.ResourceArgs{Handle: 1, Target: 3, Format: 67, Bind: bind, Width: 8, Height: 8, Depth: 8, ArraySize: 1}},
		{"cube", 492, vtest.ResourceArgs{Handle: 1, Target: 4, Format: 67, Bind: bind, Width: 16, Height: 16, Depth: 1, ArraySize: 6}},
	}
	for _, tt := range tests {
		dec := newDecoder(newDrawDevice())
		err := dec.CreateResource(tt.args)
		dec.Close()
		switch size := capsWord(t, v2, tt.off); {
		case err != nil && size != 1:
			t.Errorf("%s: the set allows textures up to the size %d, but the decoder refuses one: %v", tt.name, size, err)
		case err == nil && size < tt.args.Width:
			t.Errorf("%s: the decoder accepts the size %d, but the set allows only %d", tt.name, tt.args.Width, size)
		}
	}
}

// mustCreateTexture creates a resource and fails the test unless it made one GPU texture. A format
// that the decoder keeps without a GPU object makes no texture.
func mustCreateTexture(t *testing.T, dec *Decoder, dev *fakeDevice, a vtest.ResourceArgs) {
	t.Helper()
	before := dev.textures
	mustCreateResource(t, dec, a)
	if dev.textures != before+1 {
		t.Fatalf("format %d made %d textures, want 1", a.Format, dev.textures-before)
	}
}

func TestCapsRendererName(t *testing.T) {
	tests := []struct {
		name    string
		adapter string
		want    string
	}{
		{"empty", "", ""},
		{"63 bytes", strings.Repeat("a", 63), strings.Repeat("a", 63)},
		{"64 bytes", strings.Repeat("b", 64), strings.Repeat("b", 63)},
		{"22 korean letters", strings.Repeat("한", 22), strings.Repeat("한", 21)},
		{"one byte and 21 korean letters", "a" + strings.Repeat("한", 21), "a" + strings.Repeat("한", 20)},
		{"nul and newline", "gg\x00fx\nabc", "ggfxabc"},
	}
	for _, tt := range tests {
		_, v2 := Caps(tt.adapter)
		want := make([]byte, 64)
		copy(want, tt.want)
		if got := v2[696:760]; !bytes.Equal(got, want) {
			t.Errorf("%s: renderer field = %q, want %q", tt.name, got, want)
		}
	}
}

func TestCapsFreshSlices(t *testing.T) {
	v1a, v2a := Caps("ggfx")
	v1b, v2b := Caps("ggfx")
	if &v1a[0] == &v1b[0] || &v2a[0] == &v2b[0] {
		t.Error("two calls return a slice with the same memory")
	}
	want := bytes.Clone(v2a)
	for i := range v1a {
		v1a[i] = 0xff
	}
	if !bytes.Equal(v2a, want) {
		t.Error("writing v1 changed v2: the two sets share memory")
	}
}

func TestCapsRecordedSizes(t *testing.T) {
	v1, v2 := Caps("ggfx")

	// GET_CAPS2 reply: a header with the length word 1385, then the body.
	reply := recordedReply(t, "testdata/triangle.stream", proto.MsgGetCaps2)
	if len(reply) != 8+1384 {
		t.Fatalf("GET_CAPS2 reply has %d bytes, want 1392", len(reply))
	}
	if got := binary.LittleEndian.Uint32(reply); got != 1385 {
		t.Errorf("GET_CAPS2 length word = %d, want 1385", got)
	}
	body := reply[8:]
	if len(body) != len(v2) {
		t.Errorf("recorded v2 has %d bytes, Caps has %d", len(body), len(v2))
	}
	if !bytes.HasPrefix(body[696:], []byte("LLVMPIPE")) {
		t.Errorf("recorded renderer at offset 696 is %q, want LLVMPIPE", body[696:704])
	}

	// GET_CAPS reply: a header with the length word 309, then 308 bytes.
	reply1 := recordedReply(t, "testdata/triangle.stream", proto.MsgGetCaps)
	if len(reply1) != 8+len(v1) {
		t.Errorf("recorded GET_CAPS reply has %d bytes, want %d", len(reply1), 8+len(v1))
	}
}

// recordedLimit returns a limit that Mesa reported to a guest.
func recordedLimit(t *testing.T, name string) int {
	t.Helper()
	text, err := os.ReadFile(limitedDir + "/configs.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(text), "limit "+name+" ")
	line, _, _ := strings.Cut(rest, "\n")
	limit, err := strconv.Atoi(strings.TrimSpace(line)) // Git can write CRLF on Windows
	if err != nil {
		t.Fatalf("configs.txt has no number for %s: %v", name, err)
	}
	return limit
}

// TestRecordedLimits compares the limits that Mesa reported to a guest with the words of the set. Mesa
// reports 4096 uniform vectors for a vertex shader, one more than the set gives and the decoder accepts.
func TestRecordedLimits(t *testing.T) {
	_, v2 := Caps("ggfx")
	limits := []struct {
		name string
		want uint32
	}{
		{"GL_MAX_TEXTURE_SIZE", capsWord(t, v2, 484)},
		{"GL_MAX_3D_TEXTURE_SIZE_OES", capsWord(t, v2, 488)},
		{"GL_MAX_CUBE_MAP_TEXTURE_SIZE", capsWord(t, v2, 492)},
		{"GL_MAX_VERTEX_UNIFORM_VECTORS", capsWord(t, v2, 832)/16 + 1},
	}
	for _, l := range limits {
		if got := recordedLimit(t, l.name); got != int(l.want) {
			t.Errorf("%s is %d in configs.txt, want %d", l.name, got, l.want)
		}
	}
}

func TestCapsFile(t *testing.T) {
	_, want := Caps("ggfx")
	got, err := os.ReadFile(limitedDir + "/caps_v2.bin")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("caps_v2.bin differs from Caps(\"ggfx\") v2: record again with virgl/testdata/record/run.sh and CAPS=<path of caps_v2.bin>")
	}
}

// replyBody returns the body of the reply to the first request with the ID id in a recording.
func replyBody(t *testing.T, path string, id uint32) []byte {
	t.Helper()
	reply := recordedReply(t, path, id)
	if len(reply) < 8 {
		t.Fatalf("%s: reply to request %d has %d bytes", path, id, len(reply))
	}
	return reply[8:]
}

// commandCounts walks the SUBMIT_CMD messages of a recording with proto.Next.
// It returns the count of each command number and the count of each object type of CREATE_OBJECT.
func commandCounts(t *testing.T, path string) (cmds, objs map[uint8]int) {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	cmds = map[uint8]int{}
	objs = map[uint8]int{}
	for _, m := range msgs {
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != proto.MsgSubmitCmd {
			continue
		}
		words, err := proto.Words(m.Data[8:])
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for len(words) > 0 {
			cmd, obj, _, rest, err := proto.Next(words)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			cmds[cmd]++
			if cmd == proto.CmdCreateObject {
				objs[obj]++
			}
			words = rest
		}
	}
	return cmds, objs
}

// messageCounts returns the count of each vtest ID of the client messages of a recording.
func messageCounts(t *testing.T, path string) map[uint32]int {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[uint32]int{}
	for _, m := range msgs {
		if !m.Server && len(m.Data) >= 8 {
			counts[binary.LittleEndian.Uint32(m.Data[4:8])]++
		}
	}
	return counts
}

// compareCounts reports each number whose count differs from the table. A number that is not in a map counts as 0.
func compareCounts[K comparable](t *testing.T, what string, name func(K) string, got, want map[K]int) {
	t.Helper()
	keys := map[K]bool{}
	for k := range got {
		keys[k] = true
	}
	for k := range want {
		keys[k] = true
	}
	for k := range keys {
		if got[k] != want[k] {
			t.Errorf("%s: %s (%v) count %d, want %d", what, name(k), k, got[k], want[k])
		}
	}
}

func TestLimitedRecordings(t *testing.T) {
	caps1, caps2 := Caps("ggfx")
	tests := []struct {
		file string
		cmds map[uint8]int
		objs map[uint8]int
		ids  map[uint32]int
	}{
		{"clear.stream",
			map[uint8]int{1: 3, 5: 1, 7: 1, 28: 1, 29: 1},
			map[uint8]int{4: 2, 8: 1},
			map[uint32]int{1: 1, 2: 1, 4: 5, 6: 1, 7: 11, 8: 1, 9: 1}},
		{"triangle.stream",
			map[uint8]int{1: 7, 2: 4, 4: 1, 5: 1, 6: 1, 7: 1, 8: 1, 14: 1, 22: 1, 28: 1, 29: 1, 31: 2},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 2, 5: 1, 8: 1},
			map[uint32]int{1: 1, 2: 2, 4: 5, 5: 1, 6: 1, 7: 11, 8: 1, 9: 1}},
		{"scene.stream",
			map[uint8]int{1: 9, 2: 8, 4: 1, 5: 1, 6: 1, 7: 1, 8: 5, 11: 5, 12: 10, 14: 1, 15: 1, 22: 1, 28: 2, 29: 1, 31: 2},
			map[uint8]int{1: 2, 2: 2, 3: 1, 4: 2, 5: 1, 8: 1},
			map[uint32]int{1: 1, 2: 3, 4: 17, 5: 3, 6: 2, 7: 36, 8: 1, 9: 1}},
		{"texture.stream",
			map[uint8]int{1: 19, 2: 4, 4: 1, 5: 1, 6: 13, 7: 1, 8: 13, 10: 13, 14: 1, 18: 13, 22: 1, 28: 1, 29: 1, 31: 6},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 4, 5: 1, 6: 4, 7: 6, 8: 1},
			map[uint32]int{1: 1, 2: 18, 4: 1, 5: 17, 6: 1, 7: 7, 8: 1, 9: 1}},
		{"arith.stream",
			map[uint8]int{1: 11, 2: 4, 4: 1, 5: 1, 6: 12, 7: 1, 8: 12, 12: 20, 14: 1, 22: 1, 28: 1, 29: 1, 31: 6},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 6, 5: 1, 8: 1},
			map[uint32]int{1: 1, 2: 13, 4: 1, 5: 12, 6: 1, 7: 3, 8: 1, 9: 1}},
		{"integer.stream",
			map[uint8]int{1: 9, 2: 4, 4: 1, 5: 1, 6: 12, 7: 1, 8: 12, 12: 12, 14: 1, 22: 1, 28: 1, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 4, 5: 1, 8: 1},
			map[uint32]int{1: 1, 2: 13, 4: 1, 5: 12, 6: 1, 7: 3, 8: 1, 9: 1}},
		{"kill.stream",
			map[uint8]int{1: 11, 2: 5, 4: 2, 5: 2, 6: 2, 7: 2, 8: 2, 12: 2, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 2, 3: 1, 4: 4, 5: 1, 8: 2},
			map[uint32]int{1: 1, 2: 4, 4: 2, 5: 2, 6: 2, 7: 5, 8: 1, 9: 1}},
		{"branch.stream",
			map[uint8]int{1: 14, 2: 4, 4: 1, 5: 1, 6: 10, 7: 1, 8: 10, 10: 5, 12: 10, 14: 1, 18: 5, 22: 1, 28: 1, 29: 1, 31: 6},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 6, 5: 1, 6: 1, 7: 2, 8: 1},
			map[uint32]int{1: 1, 2: 12, 4: 1, 5: 11, 6: 1, 7: 4, 8: 1, 9: 1}},
		{"loop.stream",
			map[uint8]int{1: 14, 2: 5, 4: 1, 5: 1, 6: 8, 7: 1, 8: 8, 10: 1, 12: 7, 14: 1, 18: 1, 22: 1, 28: 1, 29: 1, 31: 6},
			map[uint8]int{1: 1, 2: 1, 3: 1, 4: 6, 5: 2, 6: 1, 7: 1, 8: 1},
			map[uint32]int{1: 1, 2: 10, 4: 1, 5: 9, 6: 1, 7: 4, 8: 1, 9: 1}},
		{"deriv.stream",
			map[uint8]int{1: 14, 2: 5, 4: 2, 5: 2, 6: 4, 7: 2, 8: 4, 10: 2, 12: 4, 14: 1, 18: 2, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 2, 3: 1, 4: 4, 5: 1, 6: 2, 7: 1, 8: 2},
			map[uint32]int{1: 1, 2: 7, 4: 2, 5: 6, 6: 2, 7: 8, 8: 1, 9: 1}},
		{"stencil.stream",
			map[uint8]int{1: 16, 2: 13, 4: 2, 5: 3, 6: 8, 7: 4, 8: 8, 12: 8, 13: 4, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 2, 2: 2, 3: 3, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 9, 4: 2, 5: 8, 6: 2, 7: 8, 8: 1, 9: 1}},
		{"depth.stream",
			map[uint8]int{1: 14, 2: 9, 4: 4, 5: 3, 6: 12, 7: 4, 8: 12, 12: 24, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 2, 3: 2, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 11, 4: 2, 5: 12, 6: 2, 7: 10, 8: 1, 9: 1}},
		{"dsclear.stream",
			map[uint8]int{1: 14, 2: 12, 4: 2, 5: 3, 6: 16, 7: 8, 8: 16, 12: 24, 13: 12, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 2, 3: 2, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 13, 4: 2, 5: 16, 6: 2, 7: 12, 8: 1, 9: 1}},
		{"dsafields.stream",
			map[uint8]int{1: 69, 2: 153, 4: 2, 5: 3, 6: 144, 7: 4, 8: 144, 12: 50, 13: 45, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 3, 2: 2, 3: 55, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 77, 4: 2, 5: 144, 6: 2, 7: 76, 8: 1, 9: 1}},
		{"stencilref.stream",
			map[uint8]int{1: 16, 2: 13, 4: 2, 5: 3, 6: 18, 7: 4, 8: 18, 12: 14, 13: 18, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 2, 2: 2, 3: 3, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 14, 4: 2, 5: 18, 6: 2, 7: 13, 8: 1, 9: 1}},
		{"stencilref2.stream",
			map[uint8]int{1: 17, 2: 13, 4: 1, 5: 2, 6: 10, 7: 2, 8: 10, 12: 11, 13: 9, 14: 1, 22: 1, 28: 1, 29: 1, 31: 2},
			map[uint8]int{1: 2, 2: 1, 3: 9, 4: 2, 5: 1, 8: 2},
			map[uint32]int{1: 1, 2: 12, 4: 1, 5: 10, 6: 1, 7: 3, 8: 1, 9: 1}},
		{"depthtex.stream",
			map[uint8]int{1: 25, 2: 11, 4: 2, 5: 6, 6: 10, 7: 4, 8: 10, 10: 2, 12: 14, 14: 1, 18: 2, 22: 1, 28: 2, 29: 1, 31: 8},
			map[uint8]int{1: 1, 2: 2, 3: 2, 4: 8, 5: 2, 6: 2, 7: 1, 8: 7},
			map[uint32]int{1: 1, 2: 13, 4: 2, 5: 10, 6: 2, 7: 9, 8: 1, 9: 1}},
		{"offset.stream",
			map[uint8]int{1: 18, 2: 12, 4: 2, 5: 3, 6: 6, 7: 4, 8: 6, 12: 8, 14: 1, 22: 1, 28: 2, 29: 1, 31: 4},
			map[uint8]int{1: 1, 2: 6, 3: 2, 4: 4, 5: 1, 8: 4},
			map[uint32]int{1: 1, 2: 8, 4: 2, 5: 6, 6: 2, 7: 7, 8: 1, 9: 1}},
		{"offset2.stream",
			map[uint8]int{1: 9, 2: 5, 4: 1, 5: 2, 6: 2, 7: 2, 8: 2, 12: 3, 14: 1, 22: 1, 28: 1, 29: 1, 31: 2},
			map[uint8]int{1: 1, 2: 2, 3: 1, 4: 2, 5: 1, 8: 2},
			map[uint32]int{1: 1, 2: 4, 4: 1, 5: 2, 6: 1, 7: 3, 8: 1, 9: 1}},
	}
	for _, tt := range tests {
		path := limitedDir + "/" + tt.file
		cmds, objs := commandCounts(t, path)
		compareCounts(t, tt.file, proto.CmdName, cmds, tt.cmds)
		compareCounts(t, tt.file+" objects", proto.ObjectName, objs, tt.objs)
		compareCounts(t, tt.file+" messages", func(id uint32) string { return fmt.Sprintf("ID %d", id) },
			messageCounts(t, path), tt.ids)

		// The replies hold the capability sets that the recorder was given.
		if got := replyBody(t, path, proto.MsgGetCaps2); !bytes.Equal(got, caps2) {
			t.Errorf("%s: GET_CAPS2 reply differs from the set of Caps(\"ggfx\")", tt.file)
		}
		if got := replyBody(t, path, proto.MsgGetCaps); !bytes.Equal(got, caps1) {
			t.Errorf("%s: GET_CAPS reply differs from the first 308 bytes of Caps(\"ggfx\")", tt.file)
		}
	}
}
