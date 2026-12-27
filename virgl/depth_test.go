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
	"fmt"
	"math"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// limitedDSAFields is the recording with one draw for each changed DSA field value.
const limitedDSAFields = "testdata/limited/dsafields.stream"

// depthTexArgs returns the arguments of a 2D texture of format 20 (S8_UINT_Z24_UNORM) with the bind flags.
func depthTexArgs(handle, width, height, bind uint32) vtest.ResourceArgs {
	return vtest.ResourceArgs{
		Handle: handle, Target: proto.TargetTexture2D, Format: proto.FormatS8UintZ24Unorm,
		Bind: bind, Width: width, Height: height, Depth: 1, ArraySize: 1,
	}
}

// depthTextureCall is the device call that creates a depth texture of format 20 with the usage bits.
func depthTextureCall(w, h int, u gpu3d.Usage) string {
	return fmt.Sprintf("new-texture %+v", gpu3d.TextureDesc{Width: w, Height: h, Format: gpu3d.FormatD24S8, Usage: u})
}

// dsaWordsCmd returns CREATE_OBJECT of a DSA with S0, the front word S1, the back word S2, and the alpha
// reference 0.
func dsaWordsCmd(handle, s0, s1, s2 uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectDSA, handle, s0, s1, s2, 0)
}

// stencilRefCmd returns SET_STENCIL_REF. The front reference is in bits 0 to 7 and the back reference is
// in bits 8 to 15.
func stencilRefCmd(word uint32) []uint32 {
	return cmdWords(proto.CmdSetStencilRef, 0, word)
}

// clearDepthCmd returns CLEAR with the buffers word, a zero color, the depth as a float64 in two words,
// and the stencil word.
func clearDepthCmd(buffers uint32, depth float64, stencil uint32) []uint32 {
	bits := math.Float64bits(depth)
	return cmdWords(proto.CmdClear, 0, buffers, 0, 0, 0, 0, uint32(bits), uint32(bits>>32), stencil)
}

// stencilWord returns the S1 or S2 word of a DSA: the enable bit, the function, the fail, depth fail,
// and pass operations, the value mask, and the write mask.
func stencilWord(on bool, fn, fail, depthFail, pass, valueMask, writeMask uint8) uint32 {
	w := uint32(fn)<<1 | uint32(fail)<<4 | uint32(pass)<<7 | uint32(depthFail)<<10 |
		uint32(valueMask)<<13 | uint32(writeMask)<<21
	if on {
		w |= 1
	}
	return w
}

// onFace returns a decoded stencil face that is on, with the masks 0xff.
func onFace(fn, fail, depthFail, pass uint8) stencilFace {
	return stencilFace{enabled: true, fn: fn, failOp: fail, depthFailOp: depthFail, passOp: pass, valueMask: 0xff, writeMask: 0xff}
}

// oneSided returns the decoded DSA of S0 s0 with the front face f. The back word copies f with the
// enable bit off, as Mesa sends a stencil test that is the same for both faces.
func oneSided(s0 dsaObject, f stencilFace) dsaObject {
	back := f
	back.enabled = false
	s0.stencil = [2]stencilFace{f, back}
	return s0
}

// depthOnly returns the decoded DSA of a depth test without a stencil test.
func depthOnly(test, write bool, fn uint8) dsaObject {
	return dsaObject{depthTest: test, depthWrite: write, depthFunc: fn}
}

// alwaysWrite is the decoded S0 0x1f: the depth test on with the function ALWAYS and the depth write on.
var alwaysWrite = depthOnly(true, true, gpu3d.CompareAlways)

// dsaFieldCases lists DSA objects of dsafields.stream by handle, with their words and their decoded state.
// The comments give the rows 0 to 7 of the field scene, as in draw_dsafields of record/triangle.c and in
// the README of testdata/limited. Each row changes one field, and row 5 changes the two masks.
var dsaFieldCases = []struct {
	handle uint32
	words  [3]uint32 // S0, S1, and S2 of the recording
	want   dsaObject
}{
	// Row 0: the depth functions. S0 bit 0 turns on the test, bit 1 the write, and bits 2 to 4 hold the function.
	{0x05, [3]uint32{0x1f, 0, 0}, alwaysWrite},
	{0x09, [3]uint32{0x01, 0, 0}, depthOnly(true, false, gpu3d.CompareNever)},
	{0x0b, [3]uint32{0x05, 0, 0}, depthOnly(true, false, gpu3d.CompareLess)},
	{0x0c, [3]uint32{0x09, 0, 0}, depthOnly(true, false, gpu3d.CompareEqual)},
	{0x0d, [3]uint32{0x0d, 0, 0}, depthOnly(true, false, gpu3d.CompareLEqual)},
	{0x0e, [3]uint32{0x11, 0, 0}, depthOnly(true, false, gpu3d.CompareGreater)},
	{0x0f, [3]uint32{0x15, 0, 0}, depthOnly(true, false, gpu3d.CompareNotEqual)},
	{0x10, [3]uint32{0x19, 0, 0}, depthOnly(true, false, gpu3d.CompareGEqual)},
	{0x11, [3]uint32{0x1d, 0, 0}, depthOnly(true, false, gpu3d.CompareAlways)},
	// Row 1: the stencil functions in bits 1 to 3 of S1.
	{0x13, [3]uint32{0x1f, 0x1fffe001, 0x1fffe000}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, 0, 0, 0))},
	{0x14, [3]uint32{0x1f, 0x1fffe003, 0x1fffe002}, oneSided(alwaysWrite, onFace(gpu3d.CompareLess, 0, 0, 0))},
	{0x15, [3]uint32{0x1f, 0x1fffe005, 0x1fffe004}, oneSided(alwaysWrite, onFace(gpu3d.CompareEqual, 0, 0, 0))},
	{0x16, [3]uint32{0x1f, 0x1fffe007, 0x1fffe006}, oneSided(alwaysWrite, onFace(gpu3d.CompareLEqual, 0, 0, 0))},
	{0x17, [3]uint32{0x1f, 0x1fffe009, 0x1fffe008}, oneSided(alwaysWrite, onFace(gpu3d.CompareGreater, 0, 0, 0))},
	{0x18, [3]uint32{0x1f, 0x1fffe00b, 0x1fffe00a}, oneSided(alwaysWrite, onFace(gpu3d.CompareNotEqual, 0, 0, 0))},
	{0x19, [3]uint32{0x1f, 0x1fffe00d, 0x1fffe00c}, oneSided(alwaysWrite, onFace(gpu3d.CompareGEqual, 0, 0, 0))},
	{0x1a, [3]uint32{0x1f, 0x1fffe00f, 0x1fffe00e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, 0))},
	// Row 2: the fail operations in bits 4 to 6, with the function NEVER.
	{0x1b, [3]uint32{0x1f, 0x1fffe011, 0x1fffe010}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilZero, 0, 0))},
	{0x1c, [3]uint32{0x1f, 0x1fffe021, 0x1fffe020}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilReplace, 0, 0))},
	{0x1d, [3]uint32{0x1f, 0x1fffe031, 0x1fffe030}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilIncr, 0, 0))},
	{0x1e, [3]uint32{0x1f, 0x1fffe041, 0x1fffe040}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilDecr, 0, 0))},
	{0x1f, [3]uint32{0x1f, 0x1fffe071, 0x1fffe070}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilInvert, 0, 0))},
	{0x20, [3]uint32{0x1f, 0x1fffe051, 0x1fffe050}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilIncrWrap, 0, 0))},
	{0x21, [3]uint32{0x1f, 0x1fffe061, 0x1fffe060}, oneSided(alwaysWrite, onFace(gpu3d.CompareNever, gpu3d.StencilDecrWrap, 0, 0))},
	// Row 3: the depth fail operations in bits 10 to 12, with the depth function NEVER.
	{0x22, [3]uint32{0x03, 0x1fffe00f, 0x1fffe00e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, 0, 0))},
	{0x23, [3]uint32{0x03, 0x1fffe40f, 0x1fffe40e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilZero, 0))},
	{0x24, [3]uint32{0x03, 0x1fffe80f, 0x1fffe80e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilReplace, 0))},
	{0x25, [3]uint32{0x03, 0x1fffec0f, 0x1fffec0e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilIncr, 0))},
	{0x26, [3]uint32{0x03, 0x1ffff00f, 0x1ffff00e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilDecr, 0))},
	{0x27, [3]uint32{0x03, 0x1ffffc0f, 0x1ffffc0e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilInvert, 0))},
	{0x28, [3]uint32{0x03, 0x1ffff40f, 0x1ffff40e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilIncrWrap, 0))},
	{0x29, [3]uint32{0x03, 0x1ffff80f, 0x1ffff80e}, oneSided(depthOnly(true, true, gpu3d.CompareNever), onFace(gpu3d.CompareAlways, 0, gpu3d.StencilDecrWrap, 0))},
	// Row 4: the pass operations in bits 7 to 9.
	{0x12, [3]uint32{0x1f, 0x1fffe10f, 0x1fffe10e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilReplace))},
	{0x2a, [3]uint32{0x1f, 0x1fffe08f, 0x1fffe08e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilZero))},
	{0x2b, [3]uint32{0x1f, 0x1fffe18f, 0x1fffe18e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilIncr))},
	{0x2c, [3]uint32{0x1f, 0x1fffe20f, 0x1fffe20e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilDecr))},
	{0x2d, [3]uint32{0x1f, 0x1fffe38f, 0x1fffe38e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilInvert))},
	{0x2e, [3]uint32{0x1f, 0x1fffe28f, 0x1fffe28e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilIncrWrap))},
	{0x2f, [3]uint32{0x1f, 0x1fffe30f, 0x1fffe30e}, oneSided(alwaysWrite, onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilDecrWrap))},
	// Row 5, cells 0 to 3: the value masks in bits 13 to 20, with the function EQUAL.
	{0x30, [3]uint32{0x1f, 0x1ffe0005, 0x1ffe0004}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareEqual, valueMask: 0xf0, writeMask: 0xff})},
	{0x31, [3]uint32{0x1f, 0x1fe00005, 0x1fe00004}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareEqual, valueMask: 0x00, writeMask: 0xff})},
	{0x32, [3]uint32{0x1f, 0x1fe1e005, 0x1fe1e004}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareEqual, valueMask: 0x0f, writeMask: 0xff})},
	// Row 5, cells 4 to 7: the write masks in bits 21 to 28.
	{0x33, [3]uint32{0x1f, 0x01ffe10f, 0x01ffe10e}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareAlways, passOp: gpu3d.StencilReplace, valueMask: 0xff, writeMask: 0x0f})},
	{0x34, [3]uint32{0x1f, 0x1e1fe10f, 0x1e1fe10e}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareAlways, passOp: gpu3d.StencilReplace, valueMask: 0xff, writeMask: 0xf0})},
	{0x35, [3]uint32{0x1f, 0x001fe10f, 0x001fe10e}, oneSided(alwaysWrite, stencilFace{enabled: true, fn: gpu3d.CompareAlways, passOp: gpu3d.StencilReplace, valueMask: 0xff, writeMask: 0x00})},
	// Row 6: the back face. S2 bit 0 turns it on, and its fields differ from the front face.
	{0x36, [3]uint32{0x1f, 0x1fffe10f, 0x1fffe071}, dsaObject{depthTest: true, depthWrite: true, depthFunc: gpu3d.CompareAlways,
		stencil: [2]stencilFace{onFace(gpu3d.CompareAlways, 0, 0, gpu3d.StencilReplace), onFace(gpu3d.CompareNever, gpu3d.StencilInvert, 0, 0)}}},
	// Row 7: LESS with the depth write on.
	{0x37, [3]uint32{0x07, 0, 0}, depthOnly(true, true, gpu3d.CompareLess)},
}

// createdObjects returns the words of the first CREATE_OBJECT of each handle of the object type obj in a
// recording.
func createdObjects(t *testing.T, path string, obj uint8) map[uint32][]uint32 {
	t.Helper()
	out := map[uint32][]uint32{}
	for _, words := range submitWords(t, path) {
		for len(words) > 0 {
			cmd, o, args, rest, err := proto.Next(words)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if _, ok := out[args[0]]; cmd == proto.CmdCreateObject && o == obj && !ok {
				out[args[0]] = args
			}
			words = rest
		}
	}
	return out
}

// TestDSAFieldPositions decodes the DSA objects of dsafields.stream. Each case holds the words of the
// recording and the state that the draw of that case shows in dsafields.txt.
func TestDSAFieldPositions(t *testing.T) {
	created := createdObjects(t, limitedDSAFields, proto.ObjectDSA)
	for _, c := range dsaFieldCases {
		args, ok := created[c.handle]
		if !ok {
			t.Errorf("handle %#x: the recording creates no DSA with this handle", c.handle)
			continue
		}
		if got := [3]uint32(args[1:4]); got != c.words {
			t.Errorf("handle %#x: words %#x, want %#x", c.handle, got, c.words)
			continue
		}
		got := decodeDSA(args)
		got.raw = [4]uint32{}
		if got != c.want {
			t.Errorf("handle %#x: decoded %+v, want %+v", c.handle, got, c.want)
		}
	}
}

// limitedOffset is the recording of the offset scene. Its RASTERIZER objects have the polygon offset off
// and on, with two pairs of glPolygonOffset values.
const limitedOffset = "testdata/limited/offset.stream"

// TestRasterizerOffsetFields decodes the RASTERIZER objects of offset.stream. S0 bit 20 is the offset of
// filled triangles. With the handle as word 0, word 6 holds the units and word 7 the factor of
// glPolygonOffset, as float32 values. glPolygonOffset(2, 0.5) proves the order. The pbuffer draws make
// the handles 0x10 to 0x12.
func TestRasterizerOffsetFields(t *testing.T) {
	cases := []struct {
		handle        uint32
		offset        bool
		units, factor float32
	}{
		{0x07, false, 0, 0},
		{0x0a, true, -1, -1},
		{0x0b, true, 0.5, 2},
		{0x10, false, 0, 0},
		{0x11, true, -1, -1},
		{0x12, true, 0.5, 2},
	}
	created := createdObjects(t, limitedOffset, proto.ObjectRasterizer)
	for _, c := range cases {
		args, ok := created[c.handle]
		if !ok {
			t.Errorf("handle %#x: the recording creates no RASTERIZER with this handle", c.handle)
			continue
		}
		r := decodeRasterizer(args)
		units, factor := math.Float32frombits(r.raw[rsWordOffsetUnits]), math.Float32frombits(r.raw[rsWordOffsetScale])
		if r.offsetTri != c.offset || units != c.units || factor != c.factor {
			t.Errorf("handle %#x: offset %t, units %g, factor %g, want %t, %g, %g", c.handle, r.offsetTri, units, factor,
				c.offset, c.units, c.factor)
		}
	}
}

// TestDrawPolygonOffset runs draws with a polygon offset that cannot change a depth test. In these
// draws, the depth test is off, or the framebuffer has no depth surface. The stencil test does not read the
// offset depth without the depth test.
func TestDrawPolygonOffset(t *testing.T) {
	cases := []struct {
		name       string
		s0, s1, s2 uint32
		depth      bool
		want       gpu3d.DepthStencil
	}{
		{"no test", 0, 0, 0, true, gpu3d.DepthStencil{}},
		{"stencil only", 0, 0x1fffe10f, 0x1fffe10e, true, gpu3d.DepthStencil{StencilTest: true,
			Front:    gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace},
			Back:     gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace},
			ReadMask: 0xff, WriteMask: 0xff, StencilRef: 1}},
		{"depth test without a depth surface", 0x7, 0, 0, false, gpu3d.DepthStencil{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDepthFixture(t, 64, 64, proto.BindDepthStencil)
			if !c.depth {
				mustSubmit(t, dec, framebufferCmd(0, 1))
			}
			mustSubmit(t, dec, flat(rasterizerCmd(20, 1<<rsOffsetTriBit), bindObjCmd(proto.ObjectRasterizer, 20),
				dsaWordsCmd(8, c.s0, c.s1, c.s2), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(0x101), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
			if got := dev.draws[0].DepthStencil; got != c.want {
				t.Fatalf("depth and stencil %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestDSARawWords keeps the words of a DSA, so the draw can refuse the alpha test.
func TestDSARawWords(t *testing.T) {
	d := decodeDSA([]uint32{9, 0x11f, 0x1fffe10f, 0x1fffe071, 0x3f000000})
	if d.raw != [4]uint32{0x11f, 0x1fffe10f, 0x1fffe071, 0x3f000000} {
		t.Fatalf("raw %#x", d.raw)
	}
}

// TestSetStencilRef stores the reference word of SET_STENCIL_REF in the current sub-context. A command
// with a wrong word count or a bit above bit 15 changes nothing.
func TestSetStencilRef(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	if got := dec.ctx.cur().stencilRef; got != 0 {
		t.Fatalf("reference %#x before SET_STENCIL_REF, want 0", got)
	}
	mustSubmit(t, dec, stencilRefCmd(0x5a5a))
	for _, n := range []int{0, 2} {
		err := dec.Submit(cmdWords(proto.CmdSetStencilRef, 0, make([]uint32, n)...))
		wantCommandErr(t, err, 0, "SET_STENCIL_REF", fmt.Sprintf("got %d words, want 1", n))
	}
	wantCommandErr(t, dec.Submit(stencilRefCmd(0x10000)), 0, "SET_STENCIL_REF", "reference word 0x10000 has a bit above bit 15")
	if got := dec.ctx.cur().stencilRef; got != 0x5a5a {
		t.Fatalf("reference %#x after the refused commands, want 0x5a5a", got)
	}
	mustSubmit(t, dec, flat(cmdWords(proto.CmdCreateSubCtx, 0, 1), cmdWords(proto.CmdSetSubCtx, 0, 1)))
	if got := dec.ctx.cur().stencilRef; got != 0 {
		t.Fatalf("reference %#x in a new sub-context, want 0", got)
	}
	wantCalls(t, dev)
}

// TestDepthStencilOf builds the gpu3d state of each DSA and reference word. A depth format without
// stencil bits turns off the stencil test. Direct3D 11 has one reference and one pair of masks, so two
// faces that differ in one of them are refused.
func TestDepthStencilOf(t *testing.T) {
	sref := gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}
	cases := []struct {
		name       string
		s0, s1, s2 uint32
		ref        uint32
		stencil    bool // the depth format has stencil bits
		want       gpu3d.DepthStencil
		text       string
	}{
		{"all off", 0, 0, 0, 0, true, gpu3d.DepthStencil{}, ""},
		{"depth less write", 0x7, 0, 0, 0, true,
			gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareLess}, ""},
		{"depth test without write", 0x5, 0, 0, 0, true,
			gpu3d.DepthStencil{DepthTest: true, DepthFunc: gpu3d.CompareLess}, ""},
		{"depth write without test", 0x2, 0, 0, 0, true, gpu3d.DepthStencil{}, ""},
		{"one face", 0x0, 0x1fffe10f, 0x1fffe10e, 0x101, true,
			gpu3d.DepthStencil{StencilTest: true, Front: sref, Back: sref, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 1}, ""},
		{"one face takes the front reference", 0x0, 0x1fffe10f, 0x1fffe10e, 0x201, true,
			gpu3d.DepthStencil{StencilTest: true, Front: sref, Back: sref, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 1}, ""},
		{"masks", 0x0, 0x01ffe005, 0x01ffe004, 0x5a5a, true,
			gpu3d.DepthStencil{StencilTest: true, Front: gpu3d.StencilFace{Func: gpu3d.CompareEqual},
				Back: gpu3d.StencilFace{Func: gpu3d.CompareEqual}, ReadMask: 0xff, WriteMask: 0x0f, StencilRef: 0x5a}, ""},
		{"two faces", 0x1f, 0x1fffe10f, 0x1fffe071, 0x5a5a, true,
			gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways, StencilTest: true,
				Front: sref, Back: gpu3d.StencilFace{Func: gpu3d.CompareNever, FailOp: gpu3d.StencilInvert},
				ReadMask: 0xff, WriteMask: 0xff, StencilRef: 0x5a}, ""},
		{"no stencil bits", 0x7, 0x1fffe10f, 0x1fffe071, 0x201, false,
			gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareLess}, ""},
		{"two references", 0x0, 0x1fffe10f, 0x1fffe10f, 0x201, true, gpu3d.DepthStencil{},
			"two stencil faces have the references 1 and 2"},
		{"two value masks", 0x0, stencilWord(true, 7, 0, 0, 2, 0xff, 0xff), stencilWord(true, 7, 0, 0, 2, 0x0f, 0xff), 0x101, true,
			gpu3d.DepthStencil{}, "two stencil faces have the value masks 0xff and 0xf"},
		{"two write masks", 0x0, stencilWord(true, 7, 0, 0, 2, 0xff, 0xff), stencilWord(true, 7, 0, 0, 2, 0xff, 0xf0), 0x101, true,
			gpu3d.DepthStencil{}, "two stencil faces have the write masks 0xff and 0xf0"},
		{"back without front", 0x0, 0x1fffe10e, 0x1fffe10f, 0x101, true, gpu3d.DepthStencil{},
			"back stencil test is on and the front one is off"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dsa := decodeDSA([]uint32{1, c.s0, c.s1, c.s2, 0})
			got, err := depthStencilOf(dsa, c.ref, c.stencil)
			if c.text != "" {
				wantErr(t, err, c.text)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("state %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestViewportDepthRange maps the z scale and translate of a viewport to the depth range of Direct3D.
// Without clipHalfZ the range is tz - sz to tz + sz. With it the range is tz to tz + sz.
func TestViewportDepthRange(t *testing.T) {
	nan := float32(math.NaN())
	below := math.Nextafter32(0.3, 0)                      // tz one step below sz, so tz - sz is below 0
	above := math.Nextafter32(math.Nextafter32(0.5, 1), 1) // tz two steps above 0.5, so tz + sz is above 1
	cases := []struct {
		name     string
		sz, tz   float32
		halfZ    bool
		min, max float32
		text     string
	}{
		{"default", 0.5, 0.5, false, 0, 1, ""},
		{"glDepthRangef 0 0.5", 0.25, 0.25, false, 0, 0.5, ""},
		{"glDepthRangef 0.25 0.75", 0.25, 0.5, false, 0.25, 0.75, ""},
		{"empty range", 0, 0.5, false, 0.5, 0.5, ""},
		{"rounding below 0", 0.3, below, false, 0, below + 0.3, ""},
		{"rounding above 1", 0.5, above, false, above - 0.5, 1, ""},
		{"clip half z", 1, 0, true, 0, 1, ""},
		{"clip half z 0.25 0.75", 0.5, 0.25, true, 0.25, 0.75, ""},
		{"reversed", -0.5, 0.5, false, 0, 0, "viewport depth range 1 to 0 is reversed"},
		{"reversed clip half z", -1, 1, true, 0, 0, "viewport depth range 1 to 0 is reversed"},
		{"above 1", 0.5, 1, false, 0, 0, "viewport depth range 0.5 to 1.5 is outside 0 to 1"},
		{"below 0", 0.5, 0, false, 0, 0, "viewport depth range -0.5 to 0.5 is outside 0 to 1"},
		{"not finite", nan, 0.5, false, 0, 0, "is not finite"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vp, err := viewportOf([6]float32{32, 32, c.sz, 32, 32, c.tz}, c.halfZ)
			if c.text != "" {
				wantErr(t, err, c.text)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := gpu3d.Viewport{W: 64, H: 64, MinZ: c.min, MaxZ: c.max}
			if vp != want {
				t.Fatalf("viewport %+v, want %+v", vp, want)
			}
		})
	}
}

// TestDrawViewportDepthRange passes the depth range of the viewport to the draw, and refuses a reversed range.
func TestDrawViewportDepthRange(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(viewportCmd(32, 32, 0.25, 32, 32, 0.25), plainDraw(3)))
	wantCounts(t, dev, 1, 1)
	if want := (gpu3d.Viewport{W: 64, H: 64, MinZ: 0, MaxZ: 0.5}); dev.draws[0].Viewport != want {
		t.Fatalf("viewport %+v, want %+v", dev.draws[0].Viewport, want)
	}
	mustSubmit(t, dec, viewportCmd(32, 32, -0.5, 32, 32, 0.5))
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "viewport depth range 1 to 0 is reversed")
	wantCounts(t, dev, 1, 1)
}

// newDepthClearFixture returns the clear fixture with the depth texture 2 of 64 x 64 texels and its
// surface 2 as the depth surface.
func newDepthClearFixture(t *testing.T) (*Decoder, *fakeDevice) {
	t.Helper()
	dec, dev := clearSetup(t)
	mustCreateResource(t, dec, depthTexArgs(2, 64, 64, proto.BindDepthStencil))
	mustSubmit(t, dec, flat(surfaceCmd(2, 2, proto.FormatS8UintZ24Unorm), framebufferCmd(2, 1)))
	return dec, dev
}

// TestClearDepthStencil clears the depth and the stencil of the depth surface. Bit 0 selects the depth
// and bit 1 the stencil. The stencil value is the low byte of its word.
func TestClearDepthStencil(t *testing.T) {
	dec, dev := newDepthClearFixture(t)
	mustSubmit(t, dec, flat(clearDepthCmd(7, 0.25, 0x5a), clearDepthCmd(2, 0.75, 0x133), clearDepthCmd(1, 0.75, 0)))
	wantCalls(t, dev, rgbaTexture(64, 64), depthTextureCall(64, 64, gpu3d.UsageDepthStencil),
		"texture1 clear [0 0 0 0]",
		"texture2 clear-depth-stencil {Depth:true Stencil:true Z:0.25 S:90}",
		"texture2 clear-depth-stencil {Depth:false Stencil:true Z:0 S:51}",
		"texture2 clear-depth-stencil {Depth:true Stencil:false Z:0.75 S:0}")
}

// TestDepthOnlyFramebuffer clears a framebuffer that has only a depth surface, and it refuses a draw into it.
func TestDepthOnlyFramebuffer(t *testing.T) {
	dec, dev := newDepthClearFixture(t)
	mustSubmit(t, dec, flat(framebufferCmd(2), clearDepthCmd(3, 0.5, 1)))
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "no color surface is set")
	wantCalls(t, dev, rgbaTexture(64, 64), depthTextureCall(64, 64, gpu3d.UsageDepthStencil),
		"texture2 clear-depth-stencil {Depth:true Stencil:true Z:0.5 S:1}")
}

// TestClearDepthRefused refuses a depth value that is not finite or is outside 0 to 1. The value is
// verified also without a depth surface, as the color values are.
func TestClearDepthRefused(t *testing.T) {
	cases := []struct {
		name  string
		depth float64
		text  string
	}{
		{"above 1", 1.5, "clear depth 1.5 is outside 0 to 1"},
		{"below 0", -0.25, "clear depth -0.25 is outside 0 to 1"},
		{"NaN", math.NaN(), "clear depth NaN is not finite"},
		{"infinity", math.Inf(1), "clear depth +Inf is not finite"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDepthClearFixture(t)
			wantCommandErr(t, dec.Submit(clearDepthCmd(1, c.depth, 0)), 0, "CLEAR", c.text)
			noDepth, _ := clearSetup(t)
			wantCommandErr(t, noDepth.Submit(clearDepthCmd(1, c.depth, 0)), 0, "CLEAR", c.text)
			wantCalls(t, dev, rgbaTexture(64, 64), depthTextureCall(64, 64, gpu3d.UsageDepthStencil))
		})
	}
}

// TestClearRefusedClearsNothing refuses a CLEAR with one bad value or one bad surface before it clears a
// part. Each case selects color 0 and the depth, so a clear of color 0 before the refusal shows.
func TestClearRefusedClearsNothing(t *testing.T) {
	nanColor := clearDepthCmd(5, 0.5, 0)
	nanColor[2] = 0x7fc00000
	colorDepth := func(t *testing.T, dec *Decoder) {
		t.Helper()
		mustSubmit(t, dec, flat(surfaceCmd(3, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(3, 1)))
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, dec *Decoder)
		cmd   []uint32
		text  string
	}{
		{"depth above 1", nil, clearDepthCmd(5, 1.5, 0), "clear depth 1.5 is outside 0 to 1"},
		{"depth NaN with the stencil", nil, clearDepthCmd(7, math.NaN(), 0x5a), "clear depth NaN is not finite"},
		{"color NaN", nil, nanColor, "value 0 is not finite"},
		{"depth surface of a color resource", colorDepth, clearDepthCmd(5, 0.5, 0), "resource 1: not a depth resource"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDepthClearFixture(t)
			if c.setup != nil {
				c.setup(t, dec)
			}
			wantCommandErr(t, dec.Submit(c.cmd), 0, "CLEAR", c.text)
			wantCalls(t, dev, rgbaTexture(64, 64), depthTextureCall(64, 64, gpu3d.UsageDepthStencil))
		})
	}
}

// TestClearDepthWithoutTexture does nothing for the depth and stencil bits without a depth surface or
// with a depth record that has no GPU object.
func TestClearDepthWithoutTexture(t *testing.T) {
	dec, dev := clearSetup(t)
	mustSubmit(t, dec, clearDepthCmd(3, 0.5, 1))
	mustCreateResource(t, dec, depthArgs(2, 64, 64))
	mustSubmit(t, dec, flat(surfaceCmd(2, 2, proto.FormatZ32Float), framebufferCmd(2, 1), clearDepthCmd(3, 0.5, 1)))
	wantCalls(t, dev, rgbaTexture(64, 64))
}

// TestClearDepthDeviceError names the surface when the device refuses the clear.
func TestClearDepthDeviceError(t *testing.T) {
	dec, dev := newDepthClearFixture(t)
	dev.fail["texture-clear-depth-stencil"] = true
	wantCommandErr(t, dec.Submit(clearDepthCmd(1, 0.5, 0)), 0, "CLEAR", "SURFACE handle 2: clear depth and stencil")
}

// newDepthFixture returns the draw fixture with the depth texture 4 of w x h texels and the bind flags,
// and with its surface 9 as the depth surface. The color target is texture1, and the depth texture is texture2.
func newDepthFixture(t *testing.T, w, h, bind uint32) (*Decoder, *drawDevice) {
	t.Helper()
	dec, dev := newDrawFixture(t, "")
	mustCreateResource(t, dec, depthTexArgs(4, w, h, bind))
	mustSubmit(t, dec, flat(surfaceCmd(9, 4, proto.FormatS8UintZ24Unorm), framebufferCmd(9, 1)))
	return dec, dev
}

// TestDrawDepthTarget passes the depth texture and the depth and stencil state to the draw. A draw
// without a test or a depth write gets no depth target.
func TestDrawDepthTarget(t *testing.T) {
	sref := gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}
	cases := []struct {
		name       string
		s0, s1, s2 uint32
		ref        uint32
		target     bool
		want       gpu3d.DepthStencil
	}{
		{"depth less write", 0x7, 0, 0, 0, true, gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareLess}},
		{"stencil", 0x0, 0x1fffe10f, 0x1fffe10e, 0x101, true,
			gpu3d.DepthStencil{StencilTest: true, Front: sref, Back: sref, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 1}},
		{"two faces", 0x1f, 0x1fffe10f, 0x1fffe071, 0x5a5a, true,
			gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways, StencilTest: true,
				Front: sref, Back: gpu3d.StencilFace{Func: gpu3d.CompareNever, FailOp: gpu3d.StencilInvert},
				ReadMask: 0xff, WriteMask: 0xff, StencilRef: 0x5a}},
		{"all off", 0, 0, 0, 0, false, gpu3d.DepthStencil{}},
		{"write without test", 0x2, 0, 0, 0, false, gpu3d.DepthStencil{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDepthFixture(t, 64, 64, proto.BindDepthStencil)
			mustSubmit(t, dec, flat(dsaWordsCmd(8, c.s0, c.s1, c.s2), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(c.ref), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
			call := dev.draws[0]
			wantBaseCall(t, call)
			if c.target != (call.DepthTarget != nil) {
				t.Fatalf("depth target %v, want one: %t", call.DepthTarget, c.target)
			}
			if c.target {
				if got := texName(t, call.DepthTarget); got != "texture2" {
					t.Fatalf("depth target %s, want texture2", got)
				}
			}
			if call.DepthStencil != c.want {
				t.Fatalf("state %+v, want %+v", call.DepthStencil, c.want)
			}
		})
	}
}

// TestDrawDepthWithoutSurface ignores the tests of the DSA when no depth surface is set.
func TestDrawDepthWithoutSurface(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(dsaWordsCmd(8, 0x7, 0x1fffe10f, 0x1fffe071), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(0x201), plainDraw(3)))
	wantCounts(t, dev, 1, 1)
	if call := dev.draws[0]; call.DepthTarget != nil || call.DepthStencil != (gpu3d.DepthStencil{}) {
		t.Fatalf("depth target %v and state %+v, want none", call.DepthTarget, call.DepthStencil)
	}
}

// TestDrawDepthRecords draws with a depth record that has no GPU object. A test that needs the record
// is refused. Formats 18 and 21 have no stencil bits, so their stencil test is off and the draw runs.
func TestDrawDepthRecords(t *testing.T) {
	cases := []struct {
		name   string
		format uint32
		s0, s1 uint32
		text   string
	}{
		{"Z32_FLOAT depth test", proto.FormatZ32Float, 0x7, 0, "resource 4: depth record of format 18 has no GPU object"},
		{"Z24_UNORM_S8_UINT stencil", proto.FormatZ24UnormS8Uint, 0, 0x1fffe10f, "resource 4: depth record of format 19 has no GPU object"},
		{"Z32_FLOAT stencil", proto.FormatZ32Float, 0, 0x1fffe10f, ""},
		{"Z24X8_UNORM stencil", proto.FormatZ24X8Unorm, 0, 0x1fffe10f, ""},
		{"Z24X8_UNORM all off", proto.FormatZ24X8Unorm, 0, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			a := depthArgs(4, 64, 64)
			a.Format = c.format
			mustCreateResource(t, dec, a)
			mustSubmit(t, dec, flat(surfaceCmd(9, 4, c.format), framebufferCmd(9, 1),
				dsaWordsCmd(8, c.s0, c.s1, c.s1&^1), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(0x101)))
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				wantCounts(t, dev, 0, 0)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantCounts(t, dev, 1, 1)
			if call := dev.draws[0]; call.DepthTarget != nil || call.DepthStencil != (gpu3d.DepthStencil{}) {
				t.Fatalf("depth target %v and state %+v, want none", call.DepthTarget, call.DepthStencil)
			}
		})
	}
}

// TestDrawDepthRefusals refuses each draw that Direct3D 11 cannot run as the guest asks, with the reason.
// After each refusal, a draw without the refused state runs.
func TestDrawDepthRefusals(t *testing.T) {
	cases := []struct {
		name       string
		w, h       uint32
		rs         uint32 // S0 of the RASTERIZER
		s0, s1, s2 uint32
		ref        uint32
		text       string
	}{
		{"two references", 64, 64, 0, 0, 0x1fffe10f, 0x1fffe10f, 0x201, "two stencil faces have the references 1 and 2"},
		{"two value masks", 64, 64, 0, 0, stencilWord(true, 7, 0, 0, 2, 0xff, 0xff), stencilWord(true, 7, 0, 0, 2, 0xf0, 0xff), 0x101,
			"two stencil faces have the value masks 0xff and 0xf0"},
		{"two write masks", 64, 64, 0, 0, stencilWord(true, 7, 0, 0, 2, 0xff, 0xff), stencilWord(true, 7, 0, 0, 2, 0xff, 0), 0x101,
			"two stencil faces have the write masks 0xff and 0x0"},
		{"back without front", 64, 64, 0, 0, 0x1fffe10e, 0x1fffe10f, 0x101, "back stencil test is on and the front one is off"},
		{"smaller depth surface", 32, 64, 0, 0x7, 0, 0, 0, "depth surface is 32 x 64 and the color surface is 64 x 64"},
		{"smaller depth surface without a test", 64, 32, 0, 0, 0, 0, 0, "depth surface is 64 x 32 and the color surface is 64 x 64"},
		{"polygon offset with the depth test", 64, 64, 1 << rsOffsetTriBit, 0x7, 0, 0, 0,
			"polygon offset with the depth test is not supported"},
		{"polygon offset with the depth and stencil tests", 64, 64, 1 << rsOffsetTriBit, 0x7, 0x1fffe10f, 0x1fffe10e, 0x101,
			"polygon offset with the depth test is not supported"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDepthFixture(t, c.w, c.h, proto.BindDepthStencil)
			if c.rs != 0 {
				mustSubmit(t, dec, flat(rasterizerCmd(20, c.rs), bindObjCmd(proto.ObjectRasterizer, 20)))
			}
			mustSubmit(t, dec, flat(dsaWordsCmd(8, c.s0, c.s1, c.s2), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(c.ref)))
			wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", c.text)
			wantCounts(t, dev, 0, 0)
			mustSubmit(t, dec, flat(framebufferCmd(0, 1), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
		})
	}
}

// TestDrawDepthView samples a depth texture through a view of format 20. The view keeps its swizzle.
func TestDrawDepthView(t *testing.T) {
	dec, dev := newTextureFixture(t)
	mustCreateResource(t, dec, depthTexArgs(30, 4, 4, proto.BindDepthStencil|proto.BindSamplerView))
	mustSubmit(t, dec, flat(samplerViewCmd(31, 30, proto.FormatS8UintZ24Unorm, 0xa00), setViewsCmd(1, 0, 31), plainDraw(3)))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if len(call.FSTextures) != 1 {
		t.Fatalf("%d fragment bindings, want 1", len(call.FSTextures))
	}
	wantBinding(t, call.FSTextures[0], "texture3", linearClampS0)
	view := dec.ctx.cur().objects[31].(samplerViewObject)
	if got, want := view.sampledSwizzle(), [4]uint8{0, 0, 0, 5}; got != want {
		t.Fatalf("swizzle %v, want %v", got, want)
	}
}

// TestDrawDepthViewRefusals refuses a view of the depth surface of the draw, and the compare mode on a
// depth view. A view of a depth texture that is not the depth surface of the draw runs.
func TestDrawDepthViewRefusals(t *testing.T) {
	dec, dev := newTextureFixture(t)
	mustCreateResource(t, dec, depthTexArgs(30, 64, 64, proto.BindDepthStencil|proto.BindSamplerView))
	mustSubmit(t, dec, flat(
		surfaceCmd(32, 30, proto.FormatS8UintZ24Unorm), framebufferCmd(32, 1),
		dsaWordsCmd(33, 0x7, 0, 0), bindObjCmd(proto.ObjectDSA, 33),
		samplerViewCmd(31, 30, proto.FormatS8UintZ24Unorm, 0xa00), setViewsCmd(1, 0, 31)))
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "SAMPLER_VIEW handle 31: resource 30 is the depth surface of the draw")
	mustSubmit(t, dec, flat(framebufferCmd(0, 1), samplerStateCmd(34, linearClampS0|1<<15, 0), bindSamplersCmd(1, 0, 34)))
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "SAMPLER_STATE handle 34: the compare mode of a depth view is not supported")
	wantCounts(t, dev, 0, 0)
	mustSubmit(t, dec, flat(bindSamplersCmd(1, 0, 10), plainDraw(3)))
	mustSubmit(t, dec, flat(setViewsCmd(1, 0, 9), bindSamplersCmd(1, 0, 34), plainDraw(3)))
	wantCounts(t, dev, 2, 2) // the swizzle of the view is a part of the pipeline
}

// TestResourceDepthTexture creates a depth texture for format 20. Each depth texture can be a depth
// surface, and the sampler view bind adds the sampled use. Its data cannot be transferred.
func TestResourceDepthTexture(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, depthTexArgs(1, 4, 4, proto.BindDepthStencil))
	mustCreate(t, tbl, depthTexArgs(2, 4, 4, proto.BindDepthStencil|proto.BindSamplerView))
	mustCreate(t, tbl, depthTexArgs(3, 4, 4, proto.BindSamplerView))
	sampled := gpu3d.UsageDepthStencil | gpu3d.UsageSampled
	wantCalls(t, dev, depthTextureCall(4, 4, gpu3d.UsageDepthStencil), depthTextureCall(4, 4, sampled), depthTextureCall(4, 4, sampled))
	if tbl.total != 3*gpu3d.MinResourceBytes {
		t.Fatalf("total %d, want %d", tbl.total, 3*gpu3d.MinResourceBytes)
	}

	box := vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Size: 4}
	wantErr(t, tbl.put(box, make([]byte, 4)), "resource 1: depth texture has no data to transfer")
	_, err := tbl.get(box)
	wantErr(t, err, "resource 1: depth texture has no data to transfer")
	_, _, err = tbl.colorTexture(1)
	wantErr(t, err, "resource 1: not a color texture")
	_, err = tbl.gpuBuffer(1)
	wantErr(t, err, "resource 1: not a buffer")
	if tex, _, err := tbl.depthResource(1); err != nil || tex == nil {
		t.Fatalf("depthResource: texture %v error %v, want the texture", tex, err)
	}
	if tex, _, err := tbl.sampledTexture(2); err != nil || tex == nil {
		t.Fatalf("sampledTexture: texture %v error %v, want the texture", tex, err)
	}

	if err := tbl.unref(1); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 2*gpu3d.MinResourceBytes {
		t.Fatalf("total %d after unref, want %d", tbl.total, 2*gpu3d.MinResourceBytes)
	}
	wantCalls(t, dev, depthTextureCall(4, 4, gpu3d.UsageDepthStencil), depthTextureCall(4, 4, sampled),
		depthTextureCall(4, 4, sampled), "texture1 close")
}
