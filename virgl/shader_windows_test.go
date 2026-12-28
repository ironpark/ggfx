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
	"fmt"
	"image"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
)

// shaderSize is the width and height of the targets of the shader tests, in texels.
const shaderSize = 64

// recordedClear is the clear color of the recorded triangle.
var recordedClear = [4]float32{0.2, 0.4, 0.6, 1}

// passthroughVS passes the 2D position of IN[0] on, with z 0 and w 1. It declares no constant.
const passthroughVS = `VERT
DCL IN[0]
DCL OUT[0], POSITION
IMM[0] FLT32 {0, 1, 0, 0}
  0: MOV OUT[0].xy, IN[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: END
`

// fragCoordFS writes the window position of the pixel, scaled by 1/64, to red and green. It declares
// the coordinate properties that Mesa writes for gl_FragCoord.
const fragCoordFS = `FRAG
PROPERTY FS_COORD_ORIGIN LOWER_LEFT
PROPERTY FS_COORD_PIXEL_CENTER HALF_INTEGER
DCL IN[0], POSITION, LINEAR
DCL OUT[0], COLOR
IMM[0] FLT32 {0.015625, 0.015625, 0, 1}
  0: MUL OUT[0].xy, IN[0].xyxx, IMM[0].xxxx
  1: MOV OUT[0].w, IMM[0].wwww
  2: END
`

// rgAttrs maps the 2D positions of buffer 0 to slot 0.
var rgAttrs = []gpu3d.Attribute{{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F}}

// fullScreen is a triangle that covers every pixel of a target of the shader size.
var fullScreen = [][2]float32{{-1, -1}, {3, -1}, {-1, 3}}

// upperHalf is a triangle that covers every point with y from 0 to 1 and x from -1 to 1.
var upperHalf = [][2]float32{{-1, 0}, {3, 0}, {-1, 2}}

// newWARP returns a WARP device that the test closes.
func newWARP(t *testing.T) *d3d11.Device3D {
	t.Helper()
	d, err := d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: true})
	if err != nil {
		t.Fatalf("WARP device: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// forEachShaderDevice runs fn on a WARP device, and on the hardware device when it exists.
func forEachShaderDevice(t *testing.T, fn func(t *testing.T, d *d3d11.Device3D)) {
	t.Helper()
	t.Run("WARP", func(t *testing.T) { fn(t, newWARP(t)) })
	t.Run("hardware", func(t *testing.T) {
		d, err := d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: false})
		if err != nil {
			t.Skipf("no hardware device: %v", err)
		}
		t.Cleanup(d.Close)
		fn(t, d)
	})
}

// newTarget creates a size x size RGBA8 render target and clears it to c.
func newTarget(t *testing.T, d *d3d11.Device3D, size int, c [4]float32) gpu3d.Texture {
	t.Helper()
	tex, err := d.NewTexture(gpu3d.TextureDesc{
		Width: size, Height: size, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tex.Close)
	if err := tex.Clear(c); err != nil {
		t.Fatal(err)
	}
	return tex
}

// newBuffer creates a buffer of the usage that holds data.
func newBuffer(t *testing.T, d *d3d11.Device3D, data []byte, use gpu3d.Usage) gpu3d.Buffer {
	t.Helper()
	b, err := d.NewBuffer(gpu3d.BufferDesc{Size: len(data), Usage: use})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := b.Update(0, data); err != nil {
		t.Fatal(err)
	}
	return b
}

// newPipeline compiles the translated pair with the attributes and the state of the test.
func newPipeline(t *testing.T, d *d3d11.Device3D, pair shaderPair, attrs []gpu3d.Attribute, cull uint8, ccw bool) gpu3d.Pipeline {
	t.Helper()
	p, err := d.NewPipeline(gpu3d.PipelineDesc{
		VertexSource:   pair.vertexSource,
		FragmentSource: pair.fragmentSource,
		VertexEntry:    pair.vertexEntry,
		FragmentEntry:  pair.fragmentEntry,
		Attributes:     attrs,
		Blend:          gpu3d.Blend{WriteMask: 15},
		CullFace:       cull,
		FrontCCW:       ccw,
	})
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// drawFull draws count vertices of vbs into the size x size target, with the constants.
func drawFull(t *testing.T, d *d3d11.Device3D, target gpu3d.Texture, size int, pipe gpu3d.Pipeline,
	vbs []gpu3d.VertexBuffer, vs, fs []byte, count int) {
	t.Helper()
	err := d.Draw(gpu3d.DrawCall{
		Target:        target,
		Pipeline:      pipe,
		VertexBuffers: vbs,
		VSConstants:   vs,
		FSConstants:   fs,
		Viewport:      gpu3d.Viewport{W: float32(size), H: float32(size), MaxZ: 1},
		Scissor:       image.Rect(0, 0, size, size),
		Count:         count,
	})
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
}

// readPixels returns the texels of a size x size target, with rows of size*4 bytes.
func readPixels(t *testing.T, tex gpu3d.Texture, size int) []byte {
	t.Helper()
	px, err := tex.Read(image.Rect(0, 0, size, size), 4*size)
	if err != nil {
		t.Fatal(err)
	}
	return px
}

// texelAt returns the RGBA bytes of texel (x, y) of px, which has rows of size texels.
func texelAt(px []byte, size, x, y int) [4]byte {
	i := 4 * (y*size + x)
	return [4]byte{px[i], px[i+1], px[i+2], px[i+3]}
}

// closeTexel reports whether every byte of got is within tol of the byte of want.
func closeTexel(got, want [4]byte, tol int) bool {
	for i := range got {
		if d := int(got[i]) - int(want[i]); d < -tol || d > tol {
			return false
		}
	}
	return true
}

// wantTexel fails the test unless texel (x, y) is within tol of want.
func wantTexel(t *testing.T, what string, px []byte, size, x, y int, want [4]byte, tol int) {
	t.Helper()
	if got := texelAt(px, size, x, y); !closeTexel(got, want, tol) {
		t.Errorf("%s: texel (%d, %d) = %v, want %v with tolerance %d", what, x, y, got, want, tol)
	}
}

// wantImage fails at the first texel of px that is not within tol of want(x, y).
func wantImage(t *testing.T, what string, px []byte, size int, want func(x, y int) [4]byte, tol int) {
	t.Helper()
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			got, w := texelAt(px, size, x, y), want(x, y)
			if !closeTexel(got, w, tol) {
				t.Fatalf("%s: texel (%d, %d) = %v, want %v with tolerance %d", what, x, y, got, w, tol)
			}
		}
	}
}

// byteColor converts a color in 0 to 1 to the bytes of an RGBA8 texel. Values outside 0 to 1 are clamped.
func byteColor(c [4]float32) [4]byte {
	var out [4]byte
	for i, v := range c {
		out[i] = byte(math.Round(float64(min(max(v, 0), 1)) * 255))
	}
	return out
}

// putVector writes the four floats of v to the first 16 bytes of p, little-endian.
func putVector(p []byte, v [4]float32) {
	for i, f := range v {
		binary.LittleEndian.PutUint32(p[4*i:], math.Float32bits(f))
	}
}

// vectorBytes returns declared vectors of constants. The vectors come first, and zeros fill the rest.
func vectorBytes(t *testing.T, declared int, vectors [][4]float32) []byte {
	t.Helper()
	if len(vectors) > declared {
		t.Fatalf("%d constant vectors for %d declared", len(vectors), declared)
	}
	buf := make([]byte, 16*declared)
	for i, v := range vectors {
		putVector(buf[16*i:], v)
	}
	return buf
}

// vertexConstants returns the constants of a vertex shader that declares declared vectors. The
// sys vector follows them: flip, the depth change 1, and two zeros.
func vertexConstants(t *testing.T, declared int, flip float32, vectors ...[4]float32) []byte {
	t.Helper()
	sys := vectorBytes(t, 1, [][4]float32{{flip, 1, 0, 0}})
	return append(vectorBytes(t, declared, vectors), sys...)
}

// fragmentConstants returns the constants of a fragment shader that declares declared vectors.
func fragmentConstants(t *testing.T, declared int, vectors ...[4]float32) []byte {
	t.Helper()
	return vectorBytes(t, declared, vectors)
}

// positions packs 2D positions as RG32F vertices of 8 bytes each.
func positions(ps [][2]float32) []byte {
	buf := make([]byte, 8*len(ps))
	for i, p := range ps {
		binary.LittleEndian.PutUint32(buf[8*i:], math.Float32bits(p[0]))
		binary.LittleEndian.PutUint32(buf[8*i+4:], math.Float32bits(p[1]))
	}
	return buf
}

// recordedVertexData returns the vertex bytes of the first TRANSFER_PUT of the recording at path.
func recordedVertexData(t *testing.T, path string) []byte {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != proto.MsgTransferPut {
			continue
		}
		body := m.Data[8:]
		if len(body) < 44 {
			t.Fatalf("%s: TRANSFER_PUT body has %d bytes", path, len(body))
		}
		size := int(binary.LittleEndian.Uint32(body[40:44]))
		if size != 60 || len(body) != 44+size {
			t.Fatalf("%s: TRANSFER_PUT has %d bytes after its header, want 60", path, len(body)-44)
		}
		return body[44:]
	}
	t.Fatalf("%s: no TRANSFER_PUT", path)
	return nil
}

// triangleReference returns the five pixels of testdata/triangle.txt by their position.
func triangleReference(t *testing.T) map[[2]int][4]byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/triangle.txt")
	if err != nil {
		t.Fatal(err)
	}
	ref := make(map[[2]int][4]byte)
	for _, line := range strings.Split(string(raw), "\n") {
		var x, y int
		var p [4]int
		n, _ := fmt.Sscanf(line, "pixel %d %d: %d %d %d %d", &x, &y, &p[0], &p[1], &p[2], &p[3])
		if n != 6 {
			continue
		}
		ref[[2]int{x, y}] = [4]byte{byte(p[0]), byte(p[1]), byte(p[2]), byte(p[3])}
	}
	if len(ref) != 5 {
		t.Fatalf("%d pixels in triangle.txt, want 5", len(ref))
	}
	return ref
}

// renderTriangle draws the recorded triangle into a 64 x 64 target and returns its texels.
func renderTriangle(t *testing.T, d *d3d11.Device3D, pair shaderPair, vertices []byte, flip float32, frontCCW bool) []byte {
	t.Helper()
	target := newTarget(t, d, shaderSize, recordedClear)
	pipe := newPipeline(t, d, pair, []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
	}, 2, frontCCW)
	vb := newBuffer(t, d, vertices, gpu3d.UsageVertex)
	drawFull(t, d, target, shaderSize, pipe, []gpu3d.VertexBuffer{
		{Buffer: vb, Stride: 20, Offset: 0},
		{Buffer: vb, Stride: 20, Offset: 8},
	}, vertexConstants(t, pair.vertexConstants, flip), fragmentConstants(t, pair.fragmentConstants), 3)
	return readPixels(t, target, shaderSize)
}

// TestDrawVaryings draws with 16 varyings, as many as Mesa allows a guest, and with the position as one more
// input of the fragment shader. Each varying has its own color in its own column of the target. So the
// image changes when two varyings change places.
func TestDrawVaryings(t *testing.T) {
	const n = 16
	colors := make([][4]float32, n)
	for i := range colors {
		colors[i] = [4]float32{float32(16*i) / 255, float32(255-16*i) / 255, float32(i) / 255, 1}
	}
	vs, fs := varyingsPair(n)
	pair, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		target := newTarget(t, d, n, [4]float32{0, 0, 1, 1})
		vb := newBuffer(t, d, positions(fullScreen), gpu3d.UsageVertex)
		drawFull(t, d, target, n, newPipeline(t, d, pair, rgAttrs, 0, false),
			[]gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}},
			vertexConstants(t, pair.vertexConstants, -1, colors...), fragmentConstants(t, pair.fragmentConstants), 3)
		wantImage(t, "columns of 16 varyings", readPixels(t, target, n), n,
			func(x, _ int) [4]byte { return [4]byte{byte(16 * x), byte(255 - 16*x), byte(x), 255} }, 0)
	})
}

// TestShaderPipelines compiles each recorded pair with the attributes of its recording.
func TestShaderPipelines(t *testing.T) {
	triVS, triFS, clearVS, clearFS := recordedShaders(t)
	tri, err := translatePair(triVS, triFS, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	clr, err := translatePair(clearVS, clearFS, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	triAttrs := []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
	}
	clrAttrs := []gpu3d.Attribute{{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRGBA32F}}
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		newPipeline(t, d, tri, triAttrs, 2, false)
		newPipeline(t, d, clr, clrAttrs, 0, false)
	})
}

// TestShaderTriangle draws the recorded triangle with its recorded pair and vertex data.
func TestShaderTriangle(t *testing.T) {
	triVS, triFS, _, _ := recordedShaders(t)
	pair, err := translatePair(triVS, triFS, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	vertices := recordedVertexData(t, limitedTriangle)
	ref := triangleReference(t)
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		px := renderTriangle(t, d, pair, vertices, -1, false)
		for at, want := range ref {
			wantTexel(t, "recorded flip", px, shaderSize, at[0], at[1], want, 2)
		}
		// With flip 1 and the front face inverted, the picture is upside down.
		// Row 19 of the flipped picture shows row 44 of the recorded one.
		up := renderTriangle(t, d, pair, vertices, 1, true)
		wantTexel(t, "upside down", up, shaderSize, 32, 19, ref[[2]int{32, 44}], 2)
	})
}

// opCase is one opcode test. body holds the instructions, and RESULT names the destination.
type opCase struct {
	name   string
	body   []string
	consts [3][4]float32
	want   func(c [3][4]float32) [4]float32
}

// baseConsts are the constants of most opcode tests. Each sum stays below 1.
var baseConsts = [3][4]float32{
	{0.2, 0.4, 0.1, 0.3},
	{0.3, 0.1, 0.5, 0.6},
	{0.5, 0.25, 0.8, 0.9},
}

// opEach returns the vector of f for the components 0 to 3.
func opEach(f func(i int) float32) [4]float32 {
	return [4]float32{f(0), f(1), f(2), f(3)}
}

// opSplat returns v in every component.
func opSplat(v float32) [4]float32 {
	return [4]float32{v, v, v, v}
}

// opDot returns the dot product of the first n components of a and b.
func opDot(a, b [4]float32, n int) float32 {
	var s float32
	for i := 0; i < n; i++ {
		s += a[i] * b[i]
	}
	return s
}

// opFlag returns 1 for true and 0 for false.
func opFlag(b bool) float32 {
	if b {
		return 1
	}
	return 0
}

// opAbs returns the absolute value of v.
func opAbs(v float32) float32 {
	return float32(math.Abs(float64(v)))
}

// opFloor returns the largest integer that is not above v.
func opFloor(v float32) float32 {
	return float32(math.Floor(float64(v)))
}

// opcodeCases lists one test for each opcode, and the special cases of the design.
var opcodeCases = []opCase{
	{name: "MOV", body: []string{"MOV RESULT, CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return c[0] }},
	{name: "ADD", body: []string{"ADD RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[0][i] + c[1][i] })
		}},
	{name: "MUL", body: []string{"MUL RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[0][i] * c[1][i] })
		}},
	{name: "MAD", body: []string{"MAD RESULT, CONST[0], CONST[1], CONST[2]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[0][i]*c[1][i] + c[2][i] })
		}},
	{name: "DP2", body: []string{"DP2 RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(opDot(c[0], c[1], 2)) }},
	{name: "DP3", body: []string{"DP3 RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(opDot(c[0], c[1], 3)) }},
	{name: "DP4", body: []string{"DP4 RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(opDot(c[0], c[1], 4)) }},
	{name: "MIN", body: []string{"MIN RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return min(c[0][i], c[1][i]) })
		}},
	{name: "MAX", body: []string{"MAX RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return max(c[0][i], c[1][i]) })
		}},
	{name: "RCP", body: []string{"RCP TEMP[0], CONST[2]", "MUL RESULT, TEMP[0], CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return (1 / c[2][0]) * c[0][i] })
		}},
	{name: "RSQ", body: []string{"RSQ TEMP[0], -CONST[2]", "MUL RESULT, TEMP[0], CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 {
				return (1 / float32(math.Sqrt(float64(opAbs(c[2][0]))))) * c[0][i]
			})
		}},
	{name: "FLR", body: []string{"ADD TEMP[0], CONST[1], CONST[2]", "FLR RESULT, TEMP[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return opFloor(c[1][i] + c[2][i]) })
		}},
	{name: "FRC", body: []string{"ADD TEMP[0], CONST[1], CONST[2]", "FRC RESULT, TEMP[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 {
				v := c[1][i] + c[2][i]
				return v - opFloor(v)
			})
		}},
	{name: "LRP", body: []string{"LRP RESULT, CONST[0], CONST[1], CONST[2]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[0][i]*c[1][i] + (1-c[0][i])*c[2][i] })
		}},
	{name: "SLT", body: []string{"SLT RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return opFlag(c[0][i] < c[1][i]) })
		}},
	{name: "SGE", body: []string{"SGE RESULT, CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return opFlag(c[0][i] >= c[1][i]) })
		}},
	{name: "CMP", body: []string{"CMP RESULT, -CONST[0], CONST[1], CONST[2]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return c[1] }},
	{name: "saturate above one", body: []string{"ADD_SAT TEMP[0], CONST[0], CONST[2]", "ADD RESULT, TEMP[0], -CONST[1]"},
		consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return min(c[0][i]+c[2][i], 1) - c[1][i] })
		}},
	{name: "saturate below zero", body: []string{"ADD_SAT TEMP[0], CONST[1], -CONST[2]", "ADD RESULT, TEMP[0], CONST[0]"},
		consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return max(c[1][i]-c[2][i], 0) + c[0][i] })
		}},
	{name: "negation", body: []string{"ADD RESULT, -CONST[0], CONST[1]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[1][i] - c[0][i] })
		}},
	{name: "absolute value", body: []string{"ADD TEMP[0], CONST[0], -CONST[1]", "MOV RESULT, |TEMP[0]|"},
		consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return opAbs(c[0][i] - c[1][i]) })
		}},
	{name: "swizzle", body: []string{"MOV RESULT, CONST[0].wzyx"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return [4]float32{c[0][3], c[0][2], c[0][1], c[0][0]} }},
	{name: "partial mask", body: []string{"MOV RESULT, CONST[1]", "MOV RESULT.xz, CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return [4]float32{c[0][0], c[1][1], c[0][2], c[1][3]} }},
	{name: "CMP both sides", body: []string{"CMP RESULT, -CONST[0], CONST[1], CONST[2]"},
		consts: [3][4]float32{
			{0.2, 0, 0.6, 0},
			{0.3, 0.1, 0.5, 0.6},
			{0.5, 0.25, 0.8, 0.9},
		},
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 {
				if c[0][i] > 0 {
					return c[1][i]
				}
				return c[2][i]
			})
		}},
	{name: "SLT at equality", body: []string{"SLT RESULT, CONST[0], CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(0) }},
	{name: "SGE at equality", body: []string{"SGE RESULT, CONST[0], CONST[0]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(1) }},
	{name: "SSG", body: []string{"ADD TEMP[0], CONST[0], -CONST[1]", "SSG TEMP[1], TEMP[0]",
		"MAD RESULT, TEMP[1], CONST[2].yyyy, CONST[2].xxxx"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return opSign(c[0][i]-c[1][i])*c[2][1] + c[2][0] })
		}},
	{name: "SSG of zero", body: []string{"ADD TEMP[0], CONST[0], -CONST[0]", "SSG TEMP[1], -TEMP[0]",
		"MAD RESULT, TEMP[1], CONST[2].yyyy, CONST[2].yyyy"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(c[2][1]) }},
	{name: "DIV", body: []string{"DIV RESULT, CONST[0], CONST[2]"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opEach(func(i int) float32 { return c[0][i] / c[2][i] })
		}},
	{name: "POW", body: []string{"POW RESULT, CONST[2].yxzw, CONST[1].zxyw"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 {
			return opSplat(float32(math.Pow(float64(c[2][1]), float64(c[1][2]))))
		}},
	{name: "EX2", body: []string{"EX2 RESULT, -CONST[2].zyxw"}, consts: baseConsts,
		want: func(c [3][4]float32) [4]float32 { return opSplat(float32(math.Exp2(float64(-c[2][2])))) }},
}

// opSign returns 1 for a value above 0, -1 for a value below 0, and 0 for 0, as SSG does.
func opSign(v float32) float32 {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

// opcodeVS returns the vertex shader of a vertex-stage opcode test. Its varying is OUT[1].
func opcodeVS(body []string) string {
	lines := []string{
		"VERT",
		"DCL IN[0]",
		"DCL OUT[0], POSITION",
		"DCL OUT[1], GENERIC[0]",
		"DCL CONST[0..2]",
		"DCL TEMP[0..3]",
		"IMM[0] FLT32 {0, 1, 0, 0}",
	}
	insts := append([]string{
		"MOV OUT[0].xy, IN[0].xyxx",
		"MOV OUT[0].z, IMM[0].xxxx",
		"MOV OUT[0].w, IMM[0].yyyy",
	}, body...)
	return shaderText(lines, insts, "OUT[1]")
}

// opcodeFS returns the fragment shader of a fragment-stage opcode test. Its result is the color.
func opcodeFS(body []string) string {
	lines := []string{
		"FRAG",
		"DCL OUT[0], COLOR",
		"DCL CONST[0..2]",
		"DCL TEMP[0..3]",
	}
	return shaderText(lines, body, "OUT[0]")
}

// runOpcodeCase draws one opcode test into a 4 x 4 target and compares every texel with the formula.
// The vertex flag selects the vertex stage for the opcode. The other stage passes the result on.
func runOpcodeCase(t *testing.T, d *d3d11.Device3D, c opCase, vertex bool) {
	t.Helper()
	var vs, fs string
	var vsVectors, fsVectors [][4]float32
	if vertex {
		vs, fs = opcodeVS(c.body), varyingFS
		vsVectors = c.consts[:]
	} else {
		vs, fs = passthroughVS, opcodeFS(c.body)
		fsVectors = c.consts[:]
	}
	pair, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if vertex && pair.vertexConstants != 3 || !vertex && pair.fragmentConstants != 3 {
		t.Fatalf("constant counts %d and %d, want 3 in the stage of the opcode",
			pair.vertexConstants, pair.fragmentConstants)
	}
	pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
	vb := newBuffer(t, d, positions(fullScreen), gpu3d.UsageVertex)
	target := newTarget(t, d, 4, [4]float32{})
	drawFull(t, d, target, 4, pipe, []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}},
		vertexConstants(t, pair.vertexConstants, -1, vsVectors...),
		fragmentConstants(t, pair.fragmentConstants, fsVectors...), 3)
	want := byteColor(c.want(c.consts))
	wantImage(t, c.name, readPixels(t, target, 4), 4, func(x, y int) [4]byte { return want }, 2)
}

// TestShaderOpcodes runs each opcode and each special case in the vertex stage and in the fragment stage.
func TestShaderOpcodes(t *testing.T) {
	d := newWARP(t)
	for _, c := range opcodeCases {
		t.Run("vertex "+c.name, func(t *testing.T) { runOpcodeCase(t, d, c, true) })
		t.Run("fragment "+c.name, func(t *testing.T) { runOpcodeCase(t, d, c, false) })
	}
}

// TestShaderConstantsOffset verifies that the last declared constant arrives and that sys follows it.
func TestShaderConstantsOffset(t *testing.T) {
	d := newWARP(t)
	color := [4]float32{0.25, 0.5, 0.75, 1}
	junkVector := [4]float32{0.9, 0.9, 0.9, 0.9}
	clearBytes := byteColor(recordedClear)
	colorBytes := byteColor(color)
	for _, n := range []int{1, 6, 4095} {
		t.Run(fmt.Sprintf("constants %d", n), func(t *testing.T) {
			pair, err := translatePair(mustParseShader(t, lastConstantVS(n)), mustParseShader(t, varyingFS), nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if pair.vertexConstants != n {
				t.Fatalf("vertex constants %d, want %d", pair.vertexConstants, n)
			}
			pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
			vb := newBuffer(t, d, positions(upperHalf), gpu3d.UsageVertex)
			vectors := make([][4]float32, n)
			for i := range vectors {
				vectors[i] = junkVector
			}
			vectors[n-1] = color
			for _, flip := range []float32{-1, 1} {
				target := newTarget(t, d, shaderSize, recordedClear)
				drawFull(t, d, target, shaderSize, pipe, []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}},
					vertexConstants(t, n, flip, vectors...), fragmentConstants(t, pair.fragmentConstants), 3)
				want := func(x, y int) [4]byte {
					if (flip == -1) == (y >= shaderSize/2) {
						return colorBytes
					}
					return clearBytes
				}
				wantImage(t, fmt.Sprintf("flip %v", flip), readPixels(t, target, shaderSize), shaderSize, want, 2)
			}
		})
	}
}

// TestShaderFragCoord verifies that the fragment position has its origin at row 0 of the resource.
func TestShaderFragCoord(t *testing.T) {
	pair, err := translatePair(mustParseShader(t, passthroughVS), mustParseShader(t, fragCoordFS), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := newWARP(t)
	pipe := newPipeline(t, d, pair, rgAttrs, 0, false)
	vb := newBuffer(t, d, positions(fullScreen), gpu3d.UsageVertex)
	vbs := []gpu3d.VertexBuffer{{Buffer: vb, Stride: 8, Offset: 0}}
	for _, flip := range []float32{-1, 1} {
		target := newTarget(t, d, shaderSize, [4]float32{})
		drawFull(t, d, target, shaderSize, pipe, vbs,
			vertexConstants(t, pair.vertexConstants, flip), fragmentConstants(t, pair.fragmentConstants), 3)
		px := readPixels(t, target, shaderSize)
		what := fmt.Sprintf("flip %v", flip)
		wantTexel(t, what, px, shaderSize, 3, 1, byteColor([4]float32{3.5 / 64, 1.5 / 64, 0, 1}), 2)
		wantTexel(t, what, px, shaderSize, 63, 63, byteColor([4]float32{63.5 / 64, 63.5 / 64, 0, 1}), 2)
	}
}
