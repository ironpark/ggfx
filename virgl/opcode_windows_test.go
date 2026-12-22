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
	"io"
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/gpu3d"
	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Paths of the recordings of the opcode scenes.
const (
	limitedArith   = "testdata/limited/arith.stream"
	limitedInteger = "testdata/limited/integer.stream"
	limitedKill    = "testdata/limited/kill.stream"
)

// powerTolerance is the largest difference of a channel in the cells of POW, EX2, and DIV, in 1/255.
const powerTolerance = 2

// arithTolerance gives row 2 of the cells of the arithmetic scene, the cells of POW, EX2, and DIV, the
// tolerance powerTolerance. The compare and sign cells must be equal.
func arithTolerance(_, y int) int {
	if y/textureCellSide == 2 {
		return powerTolerance
	}
	return 0
}

// exactTolerance gives each pixel the tolerance 0.
func exactTolerance(_, _ int) int { return 0 }

// replayScene replays the recording at path on d and compares each pixel reply with the recording. The
// recording must hold reads pixel replies of the whole 64 x 64 target.
func replayScene(t *testing.T, d *directx.Device3D, path string, reads int, tol func(x, y int) int) {
	t.Helper()
	replaySceneWith(t, d, path, reads, func(t *testing.T, what string, _ int, got, want []byte) {
		verifyScenePixels(t, what, got, want, tol)
	})
}

// readVerifier compares pixel reply n, which the text what names, with the recording.
type readVerifier func(t *testing.T, what string, n int, got, want []byte)

// replaySceneWith replays the recording at path on d and gives each pixel reply to verify. The recording
// must hold reads pixel replies of 64 x 64 texels.
func replaySceneWith(t *testing.T, d *directx.Device3D, path string, reads int, verify readVerifier) {
	t.Helper()
	client, replies := splitRecording(t, path)
	dec := NewDecoder(d)
	t.Cleanup(dec.Close)
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, dec); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	got := out.Bytes()
	renderer := rendererName(d.AdapterName())
	pixels := 0
	for i, rec := range replies {
		if len(got) < len(rec) {
			t.Fatalf("reply %d: %d bytes left, want %d", i, len(got), len(rec))
		}
		reply := got[:len(rec)]
		got = got[len(rec):]
		switch len(rec) {
		case capsV1Reply, busyReply:
			if !bytes.Equal(reply, rec) {
				t.Errorf("reply %d differs from the recording", i)
			}
		case capsV2Reply:
			verifyCapsV2(t, i, reply, rec, renderer)
		case textureSceneRead:
			verify(t, fmt.Sprintf("read %d", pixels), pixels, reply, rec)
			pixels++
		default:
			t.Fatalf("reply %d: %d bytes, no reply of that size", i, len(rec))
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
	if pixels != reads {
		t.Fatalf("%d pixel replies, want %d", pixels, reads)
	}
}

// verifyScenePixels compares each pixel of a read of the 64 x 64 target with the recording. Pixel (x, y)
// may differ by tol(x, y) in each channel. The y of a pixel is its row in the reply.
func verifyScenePixels(t *testing.T, what string, got, want []byte, tol func(x, y int) int) {
	t.Helper()
	bad := 0
	for i := 0; i < len(want); i += 4 {
		x, y := i/4%textureSceneSide, i/4/textureSceneSide
		g, w := [4]byte(got[i:i+4]), [4]byte(want[i:i+4])
		if !closeTexel(g, w, tol(x, y)) {
			bad++
			if bad <= 8 {
				t.Errorf("%s: pixel (%d, %d) = %v, want %v with tolerance %d", what, x, y, g, w, tol(x, y))
			}
		}
	}
	if bad > 8 {
		t.Errorf("%s: %d pixels differ in all", what, bad)
	}
}

// TestArithStream replays the scene of compares, sign, POW, EX2, and DIV on each device. The compare and
// sign cells must equal the pixels of virgl_test_server. The cells of POW, EX2, and DIV may differ by 2.
func TestArithStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedArith, 1, arithTolerance)
	})
}

// TestIntegerStream replays the scene of int arithmetic and of the uniform array with a computed index
// on each device. Each pixel must equal the pixel of virgl_test_server.
func TestIntegerStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedInteger, 1, exactTolerance)
	})
}

// TestKillStream replays the scene of discard and gl_FragCoord on each device. The scene draws into a
// framebuffer object with a positive viewport scale y and into a pbuffer with a negative one. Each
// pixel of both reads must equal the pixel of virgl_test_server.
func TestKillStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedKill, 2, exactTolerance)
	})
}

// Immediates of the bits programs. IMM[0] holds the shift of each byte, IMM[1] the byte mask, and
// IMM[2] the float 1/255 in each component.
var bitsImms = []string{
	"IMM[0] UINT32 {0, 8, 16, 24}",
	"IMM[1] UINT32 {255, 255, 255, 255}",
	"IMM[2] FLT32 {0x3b808081, 0x3b808081, 0x3b808081, 0x3b808081}",
}

// bitsTail writes the four bytes of TEMP[0].x to dst as colors, the lowest byte first. Byte b gives b/255.
func bitsTail(dst string) []string {
	return []string{
		"USHR TEMP[7], TEMP[0].xxxx, IMM[0]",
		"AND TEMP[7], TEMP[7], IMM[1]",
		"I2F TEMP[7], TEMP[7]",
		"MUL " + dst + ", TEMP[7], IMM[2]",
	}
}

// bitsProgram returns the text of a shader of the stage that runs body and writes the bytes of
// TEMP[0].x. The vertex shader writes them to GENERIC[0], and the fragment shader to the color. More
// immediates follow IMM[2].
func bitsProgram(vertex bool, imms, body []string) string {
	var lines []string
	result := "OUT[0]"
	if vertex {
		lines = []string{"VERT", "DCL IN[0]", "DCL OUT[0], POSITION", "DCL OUT[1], GENERIC[0]"}
		result = "OUT[1]"
	} else {
		lines = []string{"FRAG", "DCL OUT[0], COLOR"}
	}
	lines = append(lines, "DCL CONST[0..7]", "DCL TEMP[0..7]", "DCL ADDR[0..1]")
	lines = append(lines, bitsImms...)
	for i, imm := range imms {
		lines = append(lines, fmt.Sprintf("IMM[%d] %s", len(bitsImms)+i, imm))
	}
	insts := slicesConcat(body, bitsTail("RESULT"))
	if vertex {
		last := len(bitsImms) + len(imms)
		lines = append(lines, fmt.Sprintf("IMM[%d] FLT32 {0, 1, 0, 0}", last))
		insts = slicesConcat([]string{
			"MOV OUT[0].xy, IN[0].xyxx",
			fmt.Sprintf("MOV OUT[0].z, IMM[%d].xxxx", last),
			fmt.Sprintf("MOV OUT[0].w, IMM[%d].yyyy", last),
		}, insts)
	}
	return shaderText(lines, insts, result)
}

// slicesConcat joins two lists of lines into a new list.
func slicesConcat(a, b []string) []string {
	return append(append([]string(nil), a...), b...)
}

// bitsCase is one program of the bits tests. The body computes TEMP[0].x from the constants, and want is
// its value.
type bitsCase struct {
	name   string
	imms   []string // immediates after IMM[2], from IMM[3]
	body   []string
	consts [8][4]uint32
	want   uint32
}

// constantWords returns the constant bytes of a stage that declares declared vectors. The vectors come first.
func constantWords(declared int, vectors [][4]uint32) []byte {
	buf := make([]byte, 16*declared)
	for i, v := range vectors {
		for c, w := range v {
			binary.LittleEndian.PutUint32(buf[16*i+4*c:], w)
		}
	}
	return buf
}

// runBitsCase draws one bits program in the stage of vertex into a 4 x 4 target. Each texel must hold
// the bytes of the wanted value exactly.
func runBitsCase(t *testing.T, d *directx.Device3D, c bitsCase, vertex bool) {
	t.Helper()
	text := bitsProgram(vertex, c.imms, c.body)
	vs, fs := passthroughVS, text
	if vertex {
		vs, fs = text, varyingFS
	}
	pair, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	vsConst := vertexConstants(t, pair.vertexConstants, -1)
	fsConst := fragmentConstants(t, pair.fragmentConstants)
	if vertex {
		vsConst = append(constantWords(pair.vertexConstants, c.consts[:]), vsConst[16*pair.vertexConstants:]...)
	} else {
		fsConst = constantWords(pair.fragmentConstants, c.consts[:])
	}
	pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
	vb := newBuffer(t, d, positions(fullScreen), gpu3d.UsageVertex)
	target := newTarget(t, d, 4, [4]float32{})
	drawFull(t, d, target, 4, pipe, []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}}, vsConst, fsConst, 3)
	var want [4]byte
	binary.LittleEndian.PutUint32(want[:], c.want)
	wantImage(t, fmt.Sprintf("%s = %#x", c.name, c.want), readPixels(t, target, 4), 4,
		func(x, y int) [4]byte { return want }, 0)
}

// runBitsCases runs each case in the vertex stage and in the fragment stage on WARP.
func runBitsCases(t *testing.T, cases []bitsCase) {
	t.Helper()
	d := newWARP(t)
	for _, c := range cases {
		t.Run("vertex "+c.name, func(t *testing.T) { runBitsCase(t, d, c, true) })
		t.Run("fragment "+c.name, func(t *testing.T) { runBitsCase(t, d, c, false) })
	}
}

// f32 returns the bits of v.
func f32(v float32) uint32 { return math.Float32bits(v) }

// The values of the bits tests.
const (
	allBits      = 0xffffffff // -1 as int, a NaN as float
	signBit      = 0x80000000 // -0.0 as float
	signalingNaN = 0x7f800001 // a NaN that a float move can change
	quietNaN     = 0x7fc00000
	wordA        = 0x12345678
	wordB        = 0x9abcdef0
)

// compareConsts holds the floats 0.25, 0.5, -1.5, and 0.25 in CONST[0], and a NaN and 0.25 in CONST[1].
var compareConsts = [8][4]uint32{{f32(0.25), f32(0.5), f32(-1.5), f32(0.25)}, {quietNaN, f32(0.25), 0, 0}}

// compareCases holds the float compares. Each writes all bits set or 0.
var compareCases = []bitsCase{
	{name: "FSLT true", body: []string{"FSLT TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: compareConsts, want: allBits},
	{name: "FSLT false", body: []string{"FSLT TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: compareConsts, want: 0},
	{name: "FSLT equal", body: []string{"FSLT TEMP[0], CONST[0].xxxx, CONST[0].wwww"}, consts: compareConsts, want: 0},
	{name: "FSLT negated", body: []string{"FSLT TEMP[0], -CONST[0].yyyy, CONST[0].zzzz"}, consts: compareConsts, want: 0},
	{name: "FSLT absolute", body: []string{"FSLT TEMP[0], CONST[0].yyyy, |CONST[0].zzzz|"}, consts: compareConsts, want: allBits},
	{name: "FSEQ true", body: []string{"FSEQ TEMP[0], CONST[0].xxxx, CONST[0].wwww"}, consts: compareConsts, want: allBits},
	{name: "FSEQ false", body: []string{"FSEQ TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: compareConsts, want: 0},
	{name: "FSGE equal", body: []string{"FSGE TEMP[0], CONST[0].xxxx, CONST[0].wwww"}, consts: compareConsts, want: allBits},
	{name: "FSGE false", body: []string{"FSGE TEMP[0], CONST[0].zzzz, CONST[0].xxxx"}, consts: compareConsts, want: 0},
	{name: "FSNE true", body: []string{"FSNE TEMP[0], CONST[0].xxxx, CONST[0].zzzz"}, consts: compareConsts, want: allBits},
	{name: "FSNE false", body: []string{"FSNE TEMP[0], CONST[0].xxxx, CONST[0].wwww"}, consts: compareConsts, want: 0},
	// The TGSI page names FSEQ ordered and FSNE unordered, so a NaN operand makes FSEQ false and FSNE true.
	{name: "FSEQ NaN", body: []string{"FSEQ TEMP[0], CONST[1].xxxx, CONST[1].xxxx"}, consts: compareConsts, want: 0},
	{name: "FSNE NaN", body: []string{"FSNE TEMP[0], CONST[1].xxxx, CONST[1].yyyy"}, consts: compareConsts, want: allBits},
	{name: "SLT keeps 1.0", body: []string{"SLT TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: compareConsts, want: f32(1)},
	{name: "SGE keeps 0.0", body: []string{"SGE TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: compareConsts, want: 0},
}

// integerConsts holds integer bits in CONST[0] and CONST[1].
var integerConsts = [8][4]uint32{
	{allBits, 1, 7, signBit},
	{0xf0f0f0f0, 0x3c3c3c3c, 0xfffffffe, 0xfffffffd},
	{3, 30, 33, 36},
	{4, 5, 2, 0},
}

// integerCases holds the integer opcodes. The TGSI page gives each result except the sign of MOD.
// WGSL gives a remainder the sign of the dividend.
var integerCases = []bitsCase{
	{name: "AND", body: []string{"AND TEMP[0], CONST[1].xxxx, CONST[1].yyyy"}, consts: integerConsts, want: 0x30303030},
	{name: "OR", body: []string{"OR TEMP[0], CONST[1].xxxx, CONST[0].zzzz"}, consts: integerConsts, want: 0xf0f0f0f7},
	{name: "UADD wraps", body: []string{"UADD TEMP[0], CONST[0].xxxx, CONST[3].wwww", "UADD TEMP[0], TEMP[0], CONST[0].yyyy",
		"UADD TEMP[0], TEMP[0], CONST[0].yyyy"}, consts: integerConsts, want: 1},
	{name: "I2F all bits", body: []string{"I2F TEMP[0], CONST[0].xxxx"}, consts: integerConsts, want: f32(-1)},
	{name: "I2F subnormal bits", body: []string{"I2F TEMP[0], CONST[0].zzzz"}, consts: integerConsts, want: f32(7)},
	{name: "I2F sign bit", body: []string{"I2F TEMP[0], CONST[0].wwww"}, consts: integerConsts, want: f32(-2147483648)},
	{name: "ISLT signed", body: []string{"ISLT TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: integerConsts, want: allBits},
	{name: "ISLT equal", body: []string{"ISLT TEMP[0], CONST[0].yyyy, CONST[0].yyyy"}, consts: integerConsts, want: 0},
	{name: "ISGE negative", body: []string{"ISGE TEMP[0], CONST[1].zzzz, CONST[1].wwww"}, consts: integerConsts, want: allBits},
	{name: "ISGE false", body: []string{"ISGE TEMP[0], CONST[1].wwww, CONST[1].zzzz"}, consts: integerConsts, want: 0},
	{name: "ISGE signed", body: []string{"ISGE TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "IMIN", body: []string{"IMIN TEMP[0], CONST[3].yyyy, CONST[3].xxxx"}, consts: integerConsts, want: 4},
	{name: "IMIN signed", body: []string{"IMIN TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "IMIN of the sign bit", body: []string{"IMIN TEMP[0], CONST[0].zzzz, CONST[0].wwww"}, consts: integerConsts, want: signBit},
	{name: "SHL", body: []string{"SHL TEMP[0], CONST[2].xxxx, CONST[2].yyyy"}, consts: integerConsts, want: 0xc0000000},
	{name: "SHL count 33", body: []string{"SHL TEMP[0], CONST[2].xxxx, CONST[2].zzzz"}, consts: integerConsts, want: 6},
	{name: "USHR", body: []string{"USHR TEMP[0], CONST[0].wwww, CONST[3].xxxx"}, consts: integerConsts, want: 0x08000000},
	{name: "USHR count 36", body: []string{"USHR TEMP[0], CONST[0].wwww, CONST[2].wwww"}, consts: integerConsts, want: 0x08000000},
	{name: "USHR all bits", body: []string{"USHR TEMP[0], CONST[0].xxxx, CONST[2].yyyy"}, consts: integerConsts, want: 3},
	{name: "NOT of each component", body: []string{"NOT TEMP[1], CONST[1]", "MOV TEMP[0], TEMP[1].zzzz"}, consts: integerConsts, want: 1},
	{name: "NOT", body: []string{"NOT TEMP[0], CONST[1].xxxx"}, consts: integerConsts, want: 0x0f0f0f0f},
	{name: "NOT of all bits", body: []string{"NOT TEMP[0], CONST[0].xxxx"}, consts: integerConsts, want: 0},
	{name: "XOR", body: []string{"XOR TEMP[0], CONST[1].xxxx, CONST[1].yyyy"}, consts: integerConsts, want: 0xcccccccc},
	{name: "INEG", body: []string{"INEG TEMP[0], CONST[0].zzzz"}, consts: integerConsts, want: 0xfffffff9},
	{name: "INEG of the sign bit", body: []string{"INEG TEMP[0], CONST[0].wwww"}, consts: integerConsts, want: signBit},
	{name: "IABS negative", body: []string{"IABS TEMP[0], CONST[1].wwww"}, consts: integerConsts, want: 3},
	{name: "IABS positive", body: []string{"IABS TEMP[0], CONST[0].zzzz"}, consts: integerConsts, want: 7},
	{name: "IABS of the sign bit", body: []string{"IABS TEMP[0], CONST[0].wwww"}, consts: integerConsts, want: signBit},
	{name: "ISSG negative", body: []string{"ISSG TEMP[0], CONST[1].wwww"}, consts: integerConsts, want: allBits},
	{name: "ISSG zero", body: []string{"ISSG TEMP[0], CONST[3].wwww"}, consts: integerConsts, want: 0},
	{name: "ISSG positive", body: []string{"ISSG TEMP[0], CONST[0].zzzz"}, consts: integerConsts, want: 1},
	{name: "U2F all bits", body: []string{"U2F TEMP[0], CONST[0].xxxx"}, consts: integerConsts, want: f32(4294967296)},
	{name: "U2F", body: []string{"U2F TEMP[0], CONST[2].yyyy"}, consts: integerConsts, want: f32(30)},
	{name: "UMUL wraps", body: []string{"UMUL TEMP[0], CONST[0].xxxx, CONST[0].zzzz"}, consts: integerConsts, want: 0xfffffff9},
	{name: "UMAD", body: []string{"UMAD TEMP[0], CONST[2].yyyy, CONST[0].zzzz, CONST[2].xxxx"}, consts: integerConsts, want: 213},
	{name: "UMAD wraps", body: []string{"UMAD TEMP[0], CONST[0].wwww, CONST[3].zzzz, CONST[3].yyyy"}, consts: integerConsts, want: 5},
	{name: "UDIV", body: []string{"UDIV TEMP[0], CONST[0].xxxx, CONST[3].zzzz"}, consts: integerConsts, want: 0x7fffffff},
	{name: "UDIV by zero", body: []string{"UDIV TEMP[0], CONST[0].zzzz, CONST[3].wwww"}, consts: integerConsts, want: allBits},
	{name: "UMOD", body: []string{"UMOD TEMP[0], CONST[0].xxxx, CONST[2].yyyy"}, consts: integerConsts, want: 15},
	{name: "UMOD by zero", body: []string{"UMOD TEMP[0], CONST[0].zzzz, CONST[3].wwww"}, consts: integerConsts, want: allBits},
	{name: "IDIV toward zero", body: []string{"INEG TEMP[1], CONST[0].zzzz", "IDIV TEMP[0], TEMP[1], CONST[3].zzzz"}, consts: integerConsts, want: 0xfffffffd},
	{name: "MOD of a negative value", body: []string{"INEG TEMP[1], CONST[0].zzzz", "MOD TEMP[0], TEMP[1], CONST[3].xxxx"}, consts: integerConsts, want: 0xfffffffd},
	{name: "MOD of a negative divisor", body: []string{"INEG TEMP[1], CONST[3].xxxx", "MOD TEMP[0], CONST[0].zzzz, TEMP[1]"}, consts: integerConsts, want: 3},
	{name: "IMAX signed", body: []string{"IMAX TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: 1},
	{name: "UMAX unsigned", body: []string{"UMAX TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "UMIN unsigned", body: []string{"UMIN TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: 1},
	{name: "ISHR keeps the sign", body: []string{"ISHR TEMP[0], CONST[0].wwww, CONST[3].xxxx"}, consts: integerConsts, want: 0xf8000000},
	{name: "ISHR count 36", body: []string{"ISHR TEMP[0], CONST[0].wwww, CONST[2].wwww"}, consts: integerConsts, want: 0xf8000000},
	{name: "USLT unsigned", body: []string{"USLT TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: integerConsts, want: 0},
	{name: "USLT true", body: []string{"USLT TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "USLT equal", body: []string{"USLT TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: integerConsts, want: 0},
	{name: "USGE unsigned", body: []string{"USGE TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: integerConsts, want: allBits},
	{name: "USGE false", body: []string{"USGE TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: integerConsts, want: 0},
	{name: "USGE equal", body: []string{"USGE TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "USEQ true", body: []string{"USEQ TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: integerConsts, want: allBits},
	{name: "USEQ false", body: []string{"USEQ TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: integerConsts, want: 0},
	{name: "USNE true", body: []string{"USNE TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: integerConsts, want: allBits},
	{name: "USNE false", body: []string{"USNE TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: integerConsts, want: 0},
	{name: "immediate", imms: []string{"UINT32 {4294967295, 2147483648, 2139095041, 1}"},
		body: []string{"UADD TEMP[0], IMM[3].zzzz, IMM[3].wwww"}, consts: integerConsts, want: signalingNaN + 1},
}

// mathConsts holds the floats 2.75, -2.75, 4, and 0.125 in CONST[0]. CONST[1] holds half of pi, pi, 0, and
// 3221225472, which is above the largest int. CONST[2] holds 2.25 and 2.5.
var mathConsts = [8][4]uint32{
	{f32(2.75), f32(-2.75), f32(4), f32(0.125)},
	{f32(math.Pi / 2), f32(math.Pi), 0, f32(3221225472)},
	{f32(2.25), f32(2.5), 0, 0},
}

// mathCases holds the float functions, the compares with a float result, and the conversions to an
// integer. ROUND removes the error of SQRT, LG2, SIN, and COS, which WARP does not compute exactly.
// The TGSI page does not define ROUND of a half, and WGSL gives the even integer.
var mathCases = []bitsCase{
	{name: "F2I toward zero", body: []string{"F2I TEMP[0], CONST[0].yyyy"}, consts: mathConsts, want: 0xfffffffe},
	{name: "F2U toward zero", body: []string{"F2U TEMP[0], CONST[0].xxxx"}, consts: mathConsts, want: 2},
	{name: "F2U above the int range", body: []string{"F2U TEMP[0], CONST[1].wwww"}, consts: mathConsts, want: 0xc0000000},
	{name: "TRUNC", body: []string{"TRUNC TEMP[0], CONST[0].yyyy"}, consts: mathConsts, want: f32(-2)},
	{name: "TRUNC positive", body: []string{"TRUNC TEMP[0], CONST[0].xxxx"}, consts: mathConsts, want: f32(2)},
	{name: "TRUNC of each component", body: []string{"TRUNC TEMP[1], CONST[0]", "MOV TEMP[0], TEMP[1].zzzz"}, consts: mathConsts, want: f32(4)},
	{name: "CEIL", body: []string{"CEIL TEMP[0], CONST[0].yyyy"}, consts: mathConsts, want: f32(-2)},
	{name: "CEIL positive", body: []string{"CEIL TEMP[0], CONST[0].xxxx"}, consts: mathConsts, want: f32(3)},
	{name: "ROUND", body: []string{"ROUND TEMP[0], CONST[0].xxxx"}, consts: mathConsts, want: f32(3)},
	{name: "ROUND below a half", body: []string{"ROUND TEMP[0], CONST[2].xxxx"}, consts: mathConsts, want: f32(2)},
	{name: "ROUND of a half", body: []string{"ROUND TEMP[0], CONST[2].yyyy"}, consts: mathConsts, want: f32(2)},
	{name: "SEQ equal", body: []string{"SEQ TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: mathConsts, want: f32(1)},
	{name: "SEQ different", body: []string{"SEQ TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: mathConsts, want: 0},
	{name: "SNE different", body: []string{"SNE TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: mathConsts, want: f32(1)},
	{name: "SNE equal", body: []string{"SNE TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: mathConsts, want: 0},
	{name: "SGT greater", body: []string{"SGT TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: mathConsts, want: f32(1)},
	{name: "SGT equal", body: []string{"SGT TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: mathConsts, want: 0},
	{name: "SGT less", body: []string{"SGT TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: mathConsts, want: 0},
	{name: "SLE equal", body: []string{"SLE TEMP[0], CONST[0].xxxx, CONST[0].xxxx"}, consts: mathConsts, want: f32(1)},
	{name: "SLE greater", body: []string{"SLE TEMP[0], CONST[0].xxxx, CONST[0].yyyy"}, consts: mathConsts, want: 0},
	{name: "SLE less", body: []string{"SLE TEMP[0], CONST[0].yyyy, CONST[0].xxxx"}, consts: mathConsts, want: f32(1)},
	{name: "SQRT of x to each component", body: []string{"SQRT TEMP[1], CONST[0].zxyw", "ROUND TEMP[0], TEMP[1].wwww"}, consts: mathConsts, want: f32(2)},
	{name: "LG2 of x to each component", body: []string{"LG2 TEMP[1], CONST[0].wxyz", "ROUND TEMP[0], TEMP[1].zzzz"}, consts: mathConsts, want: f32(-3)},
	{name: "SIN of x to each component", body: []string{"SIN TEMP[1], CONST[1].xyyy", "ROUND TEMP[0], TEMP[1].yyyy"}, consts: mathConsts, want: f32(1)},
	{name: "COS of x to each component", body: []string{"COS TEMP[1], CONST[1].yxxx", "ROUND TEMP[0], TEMP[1].wwww"}, consts: mathConsts, want: f32(-1)},
}

// TestShaderCompareOpcodes runs FSLT, FSEQ, FSGE, FSNE, SLT, and SGE in both stages. The first four
// write all bits set or 0, and SLT and SGE write 1.0 or 0.0.
func TestShaderCompareOpcodes(t *testing.T) {
	runBitsCases(t, compareCases)
}

// TestShaderIntegerOpcodes runs each integer opcode in both stages and compares all 32 bits of the result.
func TestShaderIntegerOpcodes(t *testing.T) {
	runBitsCases(t, integerCases)
}

// TestShaderMathOpcodes runs the compares SEQ, SNE, SGT, and SLE, the float functions, and the
// conversions to an integer in both stages.
func TestShaderMathOpcodes(t *testing.T) {
	runBitsCases(t, mathCases)
}

// edgeConsts holds a NaN, 1e20, -1e20, and -1.0 in CONST[0], and 7, 0, the sign bit, and -1 as int in
// CONST[1].
var edgeConsts = [8][4]uint32{
	{quietNaN, f32(1e20), f32(-1e20), f32(-1)},
	{7, 0, signBit, allBits},
}

// edgeCases holds operands for which the TGSI page defines no result. A guest can send them, so each one
// must have a fixed result and must not stop the device. The values are the results of today.
var edgeCases = []bitsCase{
	{name: "IDIV by zero", body: []string{"IDIV TEMP[0], CONST[1].xxxx, CONST[1].yyyy"}, consts: edgeConsts, want: 7},
	{name: "IDIV of the sign bit by -1", body: []string{"IDIV TEMP[0], CONST[1].zzzz, CONST[1].wwww"}, consts: edgeConsts, want: signBit},
	{name: "MOD by zero", body: []string{"MOD TEMP[0], CONST[1].xxxx, CONST[1].yyyy"}, consts: edgeConsts, want: 0},
	{name: "MOD of the sign bit by -1", body: []string{"MOD TEMP[0], CONST[1].zzzz, CONST[1].wwww"}, consts: edgeConsts, want: 0},
	{name: "IDIV by a zero immediate", imms: []string{"INT32 {0, 0, 0, 0}"}, body: []string{"IDIV TEMP[0], CONST[1].xxxx, IMM[3].xxxx"}, consts: edgeConsts, want: 7},
	{name: "UDIV by a zero immediate", imms: []string{"UINT32 {0, 0, 0, 0}"}, body: []string{"UDIV TEMP[0], CONST[1].xxxx, IMM[3].xxxx"}, consts: edgeConsts, want: allBits},
	{name: "F2I of a NaN", body: []string{"F2I TEMP[0], CONST[0].xxxx"}, consts: edgeConsts, want: signBit},
	{name: "F2I above the range", body: []string{"F2I TEMP[0], CONST[0].yyyy"}, consts: edgeConsts, want: 0x7fffff80},
	{name: "F2I below the range", body: []string{"F2I TEMP[0], CONST[0].zzzz"}, consts: edgeConsts, want: signBit},
	{name: "F2U of a NaN", body: []string{"F2U TEMP[0], CONST[0].xxxx"}, consts: edgeConsts, want: 0},
	{name: "F2U above the range", body: []string{"F2U TEMP[0], CONST[0].yyyy"}, consts: edgeConsts, want: 0xffffff00},
	{name: "F2U of a negative value", body: []string{"F2U TEMP[0], CONST[0].wwww"}, consts: edgeConsts, want: 0},
}

// TestShaderEdgeOpcodes runs the divisions and the conversions without a defined result in both stages.
func TestShaderEdgeOpcodes(t *testing.T) {
	runBitsCases(t, edgeCases)
}

// bitsConsts holds integers and bit patterns that a float move can change.
var bitsConsts = [8][4]uint32{
	{allBits, 1, 7, signBit},
	{wordA, signalingNaN, wordB, 0},
}

// bitsPreamble moves the integers of CONST[0] through MOV and partial write masks:
// TEMP[1] = CONST[0], TEMP[2] = (7, 1, 0, signBit), TEMP[3] = (0, 0, 8, 0) after one UADD.
var bitsPreamble = []string{
	"MOV TEMP[1], CONST[0]",
	"MOV TEMP[2].yw, TEMP[1]",
	"MOV TEMP[2].x, TEMP[1].zzzz",
	"UADD TEMP[4].zw, TEMP[1].zzzz, TEMP[1].yyyy",
	"MOV TEMP[3].z, TEMP[4].zzzz",
}

// bitsCases hold the values that keep their bits through MOV, a partial write mask, and a constant buffer.
var bitsCases = []bitsCase{
	{name: "MOV all bits", body: []string{"MOV TEMP[0], TEMP[1].xxxx"}, want: allBits},
	{name: "MOV signaling NaN", body: []string{"MOV TEMP[0], CONST[1].yyyy"}, want: signalingNaN},
	{name: "masked subnormal", body: []string{"MOV TEMP[0], TEMP[2].yyyy"}, want: 1},
	{name: "masked sign bit", body: []string{"MOV TEMP[0], TEMP[2].wwww"}, want: signBit},
	{name: "unwritten component", body: []string{"MOV TEMP[0], TEMP[2].zzzz"}, want: 0},
	{name: "I2F of a masked subnormal", body: []string{"I2F TEMP[0], TEMP[2].xxxx"}, want: f32(7)},
	{name: "I2F of all bits", body: []string{"I2F TEMP[0], TEMP[1].xxxx"}, want: f32(-1)},
	{name: "I2F of an integer result", body: []string{"I2F TEMP[0], TEMP[3].zzzz"}, want: f32(8)},
	{name: "UCMP all bits", body: []string{"UCMP TEMP[0], TEMP[1].xxxx, CONST[1].xxxx, CONST[1].zzzz"}, want: wordA},
	{name: "UCMP subnormal", body: []string{"UCMP TEMP[0], TEMP[2].yyyy, CONST[1].xxxx, CONST[1].zzzz"}, want: wordA},
	{name: "UCMP sign bit", body: []string{"UCMP TEMP[0], TEMP[2].wwww, CONST[1].yyyy, CONST[1].zzzz"}, want: signalingNaN},
	{name: "UCMP zero", body: []string{"UCMP TEMP[0], TEMP[2].zzzz, CONST[1].xxxx, CONST[1].zzzz"}, want: wordB},
}

// TestShaderBits moves integers and bit patterns through MOV, partial write masks, and the constant
// buffer in both stages. I2F and UCMP read the 32 bits of each value.
func TestShaderBits(t *testing.T) {
	cases := make([]bitsCase, len(bitsCases))
	for i, c := range bitsCases {
		c.body = slicesConcat(bitsPreamble, c.body)
		c.consts = bitsConsts
		cases[i] = c
	}
	runBitsCases(t, cases)
}

// addressConsts holds the index in CONST[0].x and the value 100 + k in CONST[k].y for k from 0 to 7.
func addressConsts(index int32) [8][4]uint32 {
	var c [8][4]uint32
	for k := range c {
		c[k] = [4]uint32{uint32(200 + k), uint32(100 + k), 0, 0}
	}
	c[0][0] = uint32(index)
	return c
}

// addressCase is one indirect read. The source names CONST with ADDR[0].x and an optional offset.
func addressCase(name, source string, index int32, want uint32) bitsCase {
	return addressCaseIn(name, "ADDR[0].x", source, index, want)
}

// addressCaseIn is one indirect read through the ADDR component addr, which UARL writes first.
func addressCaseIn(name, addr, source string, index int32, want uint32) bitsCase {
	return bitsCase{
		name:   name,
		body:   []string{"UARL " + addr + ", CONST[0].xxxx", "MOV TEMP[0], " + source + ".yyyy"},
		consts: addressConsts(index),
		want:   want,
	}
}

// TestShaderAddress reads CONST with an index in ADDR in both stages. An index inside CONST[0..7]
// reads its element. An index outside it reads 0, and the draw has no error.
func TestShaderAddress(t *testing.T) {
	runBitsCases(t, []bitsCase{
		addressCaseIn("component y", "ADDR[0].y", "CONST[ADDR[0].y]", 3, 103),
		addressCaseIn("register 1", "ADDR[1].x", "CONST[ADDR[1].x+1]", 3, 104),
		addressCase("index 3", "CONST[ADDR[0].x]", 3, 103),
		addressCase("index 7", "CONST[ADDR[0].x]", 7, 107),
		addressCase("index 2 and offset 3", "CONST[ADDR[0].x+3]", 2, 105),
		addressCase("index -2 and offset 3", "CONST[ADDR[0].x+3]", -2, 101),
		addressCase("index 9 and offset -3", "CONST[ADDR[0].x-3]", 9, 106),
		addressCase("two indexes", "CONST[0][ADDR[0].x+1]", 4, 105),
		addressCase("index 0", "CONST[ADDR[0].x]", 0, 100),
		addressCase("index -1", "CONST[ADDR[0].x]", -1, 0),
		addressCase("index 10000", "CONST[ADDR[0].x]", 10000, 0),
		addressCase("index 5 and offset 3", "CONST[ADDR[0].x+3]", 5, 0),
		addressCase("index -2147483648 and offset 3", "CONST[ADDR[0].x+3]", math.MinInt32, 0),
	})
}

// killFS discards the pixel when one component of CONST[0] is below 0. Otherwise it writes CONST[1].
const killFS = `FRAG
DCL OUT[0], COLOR
DCL CONST[0..1]
  0: KILL_IF CONST[0]
  1: MOV OUT[0], CONST[1]
  2: END
`

// TestShaderKill draws a fragment shader with KILL_IF on WARP. A component below 0 discards the pixel. A
// component of 0, -0.0, or NaN keeps it.
func TestShaderKill(t *testing.T) {
	d := newWARP(t)
	pair, err := translatePair(mustParseShader(t, passthroughVS), mustParseShader(t, killFS), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
	vb := newBuffer(t, d, positions(fullScreen), gpu3d.UsageVertex)
	color := [4]float32{0.25, 0.5, 0.75, 1}
	background := [4]float32{0, 0, 0, 1}
	for _, c := range []struct {
		name string
		src  [4]uint32
		kill bool
	}{
		{"all positive", [4]uint32{f32(1), f32(0.5), f32(2), f32(3)}, false},
		{"zero", [4]uint32{0, f32(0.5), 0, f32(1)}, false},
		{"negative zero", [4]uint32{signBit, signBit, signBit, signBit}, false},
		{"w below 0", [4]uint32{f32(1), f32(1), f32(1), f32(-0.25)}, true},
		{"x below 0", [4]uint32{f32(-1), f32(1), f32(1), f32(1)}, true},
		// The TGSI page discards when a component is below 0. A NaN is not below 0.
		{"NaN", [4]uint32{f32(1), quietNaN, f32(1), f32(1)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			target := newTarget(t, d, 4, background)
			fs := constantWords(pair.fragmentConstants, [][4]uint32{c.src, {f32(color[0]), f32(color[1]), f32(color[2]), f32(color[3])}})
			drawFull(t, d, target, 4, pipe, []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}},
				vertexConstants(t, pair.vertexConstants, -1), fs, 3)
			want := byteColor(color)
			if c.kill {
				want = byteColor(background)
			}
			wantImage(t, c.name, readPixels(t, target, 4), 4, func(x, y int) [4]byte { return want }, 0)
		})
	}
}

// TestShaderLowerLeft draws the triangle upperHalf, which covers y from 0 to 1, with fragCoordFS. It
// draws once for each sign of the viewport scale y. The kill recording gives the rule: the y of the
// position is the row of the resource plus 0.5, for both signs. The viewport puts a vertex at the row
// 32 + 32 * y for the scale 32, and at the row 32 - 32 * y for the scale -32. So the triangle covers
// the rows 32 to 63, or the rows 0 to 31. A covered pixel holds its x and y plus 0.5, scaled by 1/64.
func TestShaderLowerLeft(t *testing.T) {
	pair, err := translatePair(mustParseShader(t, passthroughVS), mustParseShader(t, fragCoordFS), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := newWARP(t)
	pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
	vb := newBuffer(t, d, positions(upperHalf), gpu3d.UsageVertex)
	for _, c := range []struct {
		scaleY      float32
		first, last int
	}{{32, 32, 63}, {-32, 0, 31}} {
		target := newTarget(t, d, shaderSize, [4]float32{})
		flip := sysVector(c.scaleY, false)[0]
		drawFull(t, d, target, shaderSize, pipe, []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}},
			vertexConstants(t, pair.vertexConstants, flip), fragmentConstants(t, pair.fragmentConstants), 3)
		want := func(x, y int) [4]byte {
			if y < c.first || y > c.last {
				return [4]byte{}
			}
			return byteColor([4]float32{(float32(x) + 0.5) / 64, (float32(y) + 0.5) / 64, 0, 1})
		}
		wantImage(t, fmt.Sprintf("viewport scale y %v", c.scaleY), readPixels(t, target, shaderSize), shaderSize, want, 0)
	}
}
