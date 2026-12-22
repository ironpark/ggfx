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
	"io"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// TestUshort2Stream replays the scene of the 2 unsigned shorts that are not normalized, format 53, on
// each device. The scene reads them from a buffer, from an interleaved buffer, from a vertex array
// object, and from a client array. Each pixel must equal the pixel of virgl_test_server.
func TestUshort2Stream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedUshort2, 1, exactTolerance)
	})
}

// TestInstancedStream replays the instanced draws on each device. The draws have four instances, one
// instance, and no instances with an element of the divisor 1. Then come an indexed draw of two
// instances and a draw with the divisors 1 and 2. Each pixel must equal the pixel of virgl_test_server.
func TestInstancedStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedInstanced, 1, exactTolerance)
	})
}

// TestConstattrStream replays the constant attributes of glVertexAttrib4f on each device. Mesa sends a
// vertex buffer with the stride 0. Each pixel must equal the pixel of virgl_test_server.
func TestConstattrStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedConstattr, 1, exactTolerance)
	})
}

// TestLinesStream replays the points, lines, strips, loops, and fans on each device. Each pixel must
// equal the pixel of virgl_test_server. One line changes its color from red to blue, and each channel of
// its pixels may differ by 1.
func TestLinesStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		replayScene(t, d, limitedLines, 1, func(x, y int) int {
			if y == 6 && x >= 50 {
				return 1
			}
			return 0
		})
	})
}

// TestPointcoordStreamRefused replays the points that read gl_PointCoord. The first draw has no sprite word
// and runs. The second draw is refused for the sprite word of its RASTERIZER. The same stream without the
// sprite word is refused for the PCOORD input of the fragment shader.
func TestPointcoordStreamRefused(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, _ := splitRecording(t, limitedPointcoord)
		const want = "DRAW_VBO: point sprite coordinate 0x100 is not supported"
		if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Serve: error %v, want the text %q", err, want)
		}
		sprite := wordsToBytes([]uint32{0xa, 0x210000c2, 0x3f800000, 0x100})
		if n := bytes.Count(client, sprite); n != 1 {
			t.Fatalf("the recording holds %d RASTERIZER 0xa objects with the sprite word 0x100, want 1", n)
		}
		plain := bytes.Replace(client, sprite, wordsToBytes([]uint32{0xa, 0x210000c2, 0x3f800000, 0}), 1)
		const semantic = "IN semantic PCOORD is not supported"
		if err := serveClient(d, plain); err == nil || !strings.Contains(err.Error(), semantic) {
			t.Fatalf("Serve without the sprite word: error %v, want the text %q", err, semantic)
		}
	})
}

// TestVformatsStreamRefused replays the scene of every vertex format. Its first attribute is GL_SHORT
// with 2 components, format 61, which the decoder refuses with the reason.
func TestVformatsStreamRefused(t *testing.T) {
	client, _ := splitRecording(t, limitedVformats)
	dec := NewDecoder(newWARP(t))
	t.Cleanup(dec.Close)
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	err := vtest.Serve(rw, dec)
	const want = "VERTEX_ELEMENTS handle 7: element 1 format 61 is not a vertex format"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Serve: %v, want an error with %q", err, want)
	}
}

// uintVS writes IN[0] to the position and IN[1] times CONST[0] to the varying.
const uintVS = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: MOV OUT[0].xy, IN[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MUL OUT[1], IN[1], CONST[0]
  4: END
`

// uintVS3 is uintVS with IN[2] added to the varying.
const uintVS3 = `VERT
DCL IN[0]
DCL IN[1]
DCL IN[2]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
DCL TEMP[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: MOV OUT[0].xy, IN[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MUL TEMP[0], IN[1], CONST[0]
  4: ADD OUT[1], TEMP[0], IN[2]
  5: END
`

// uintStride is the stride of the vertices of uintVertices: two floats and two unsigned shorts.
const uintStride = 12

// uintVertices returns six vertices of two triangles that cover the target. Each vertex holds a
// position and the unsigned shorts a and b at byte 8.
func uintVertices(a, b uint16) []byte {
	var out []byte
	for _, p := range [6][2]float32{{-1, -1}, {1, -1}, {1, 1}, {-1, -1}, {1, 1}, {-1, 1}} {
		out = binary.LittleEndian.AppendUint32(out, math.Float32bits(p[0]))
		out = binary.LittleEndian.AppendUint32(out, math.Float32bits(p[1]))
		out = binary.LittleEndian.AppendUint16(out, a)
		out = binary.LittleEndian.AppendUint16(out, b)
	}
	return out
}

// setupUintScene creates an 8 x 8 RGBA8 target that is clear to black and a buffer of uintVertices(40,
// 80). It binds uintVS with CONST[0] = (1/255, 1/255, 1, 255). It also binds the elements object 7, with
// the position at byte 0 and format 53 at byte 8 of one buffer.
func setupUintScene(t *testing.T, dec *Decoder) {
	t.Helper()
	mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 8))
	mustCreateResource(t, dec, bufArgs(2, 6*uintStride))
	putBytes(t, dec, bufBox(2, 0, 6*uintStride), uintVertices(40, 80))
	mustSubmit(t, dec, flat(
		surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm),
		framebufferCmd(0, 1),
		clearCmd(4, [4]float32{0, 0, 0, 1}),
		shaderCmd(2, proto.StageVertex, uintVS), bindStageCmd(2, proto.StageVertex),
		shaderCmd(3, proto.StageFragment, drawFS), bindStageCmd(3, proto.StageFragment),
		blendCmd(4, 0, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 4),
		rasterizerCmd(5, 0), bindObjCmd(proto.ObjectRasterizer, 5),
		dsaCmd(6, 0, 0), bindObjCmd(proto.ObjectDSA, 6),
		vertexElementsCmd(7,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR16G16Uscaled}),
		bindObjCmd(proto.ObjectVertexElements, 7),
		viewportCmd(4, 4, 0.5, 4, 4, 0.5),
		setVertexBuffersCmd([3]uint32{uintStride, 0, 2}),
		setConstantCmd(proto.StageVertex, 0, floatWords(1.0/255, 1.0/255, 1, 255)...)))
}

// uintColor is the color of setupUintScene: 40 and 80 times 1/255, 0, and the alpha 1 times 255.
var uintColor = [4]byte{40, 80, 0, 255}

// TestDrawElementOffset53 reads format 53 at byte 8 of an interleaved vertex. The shader gets the
// integers 40 and 80 as floats. An element offset of 0 reads the bits of the position instead.
func TestDrawElementOffset53(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		dec := NewDecoder(d)
		t.Cleanup(dec.Close)
		setupUintScene(t, dec)
		mustSubmit(t, dec, plainDraw(6))
		wantImage(t, "format 53 at byte 8", readScene(t, dec), 8, func(_, _ int) [4]byte { return uintColor }, 0)
	})
}

// TestDrawRefusedElementsKeepLayout replays the order of commands that ended in a CreateInputLayout
// failure. CREATE_OBJECT refuses an elements object with a format that the decoder does not draw. So
// BIND_OBJECT of its handle fails, and the elements object 7 stays bound. The next vertex shader reads
// IN[2], which object 7 does not have. The decoder refuses that draw with the reason before Direct3D,
// and the decoder continues.
func TestDrawRefusedElementsKeepLayout(t *testing.T) {
	dec := NewDecoder(newWARP(t))
	t.Cleanup(dec.Close)
	setupUintScene(t, dec)
	refused := vertexElementsCmd(8,
		[4]uint32{0, 0, 0, proto.FormatR32G32Float},
		[4]uint32{8, 0, 0, proto.FormatR16G16Uscaled},
		[4]uint32{0, 0, 0, 61})
	wantCommandErr(t, dec.Submit(refused), 0, "CREATE_OBJECT", "VERTEX_ELEMENTS handle 8: element 2 format 61 is not a vertex format")
	wantCommandErr(t, dec.Submit(bindObjCmd(proto.ObjectVertexElements, 8)), 0, "BIND_OBJECT", "handle 8: unknown handle")
	mustSubmit(t, dec, flat(shaderCmd(9, proto.StageVertex, uintVS3), bindStageCmd(9, proto.StageVertex)))
	wantCommandErr(t, dec.Submit(plainDraw(6)), 0, "DRAW_VBO",
		"the vertex shader reads IN[2], and the vertex elements object has 2 elements")
	mustSubmit(t, dec, flat(bindStageCmd(2, proto.StageVertex), plainDraw(6)))
	wantImage(t, "draw after the refusal", readScene(t, dec), 8, func(_, _ int) [4]byte { return uintColor }, 0)
}
