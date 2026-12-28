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
	"fmt"
	"image"
	"io"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// drawVS moves the position by CONST[0].xy and passes IN[1] on as GENERIC[0].
const drawVS = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: ADD OUT[0].xy, IN[0].xyxx, CONST[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MOV OUT[1], IN[1]
  4: END
`

// drawVSColor is drawVS with its color output declared as COLOR[0].
const drawVSColor = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], COLOR[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: ADD OUT[0].xy, IN[0].xyxx, CONST[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MOV OUT[1], IN[1]
  4: END
`

// drawFS copies its varying to the color.
const drawFS = `FRAG
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
  0: MOV OUT[0], IN[0]
  1: END
`

// drawFSColor copies its COLOR[0] input to the color.
const drawFSColor = `FRAG
DCL IN[0], COLOR[0], PERSPECTIVE
DCL OUT[0], COLOR
  0: MOV OUT[0], IN[0]
  1: END
`

// drawPipeline is a pipeline of drawDevice. Close records the call.
type drawPipeline struct {
	dev  *fakeDevice
	name string
}

// Close records the call of the pipeline.
func (p *drawPipeline) Close() { p.dev.record("%s close", p.name) }

// drawDevice is a fake device that accepts pipelines and draws. It embeds fakeDevice for the buffers
// and textures, and it keeps the descriptor of each pipeline and each draw call.
type drawDevice struct {
	*fakeDevice
	descs []gpu3d.PipelineDesc // descriptor of each pipeline that was created
	draws []gpu3d.DrawCall     // each draw call that was accepted
	pipes int                  // pipelines created so far

	pipeErr error // the cause that NewPipeline wraps, nil for a device that works
}

var _ gpu3d.Device = (*drawDevice)(nil)

// newDrawDevice returns a device that accepts draws.
func newDrawDevice() *drawDevice {
	return &drawDevice{fakeDevice: newFakeDevice()}
}

// NewPipeline validates desc and records it. The failure "new-pipeline" makes the call fail.
func (d *drawDevice) NewPipeline(desc gpu3d.PipelineDesc) (gpu3d.Pipeline, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.failure("new-pipeline"); err != nil {
		return nil, err
	}
	if d.pipeErr != nil {
		return nil, fmt.Errorf("new pipeline: %w", d.pipeErr)
	}
	d.pipes++
	d.descs = append(d.descs, desc)
	p := &drawPipeline{dev: d.fakeDevice, name: fmt.Sprintf("pipeline%d", d.pipes)}
	d.record("new-pipeline %s", p.name)
	return p, nil
}

// Draw validates c and records it. The failure "draw" makes the call fail.
func (d *drawDevice) Draw(c gpu3d.DrawCall) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := d.failure("draw"); err != nil {
		return err
	}
	d.draws = append(d.draws, c)
	d.record("draw first=%d count=%d", c.First, c.Count)
	return nil
}

// wantCounts fails the test unless dev holds pipes pipelines and draws draw calls.
func wantCounts(t *testing.T, dev *drawDevice, pipes, draws int) {
	t.Helper()
	if len(dev.descs) != pipes || len(dev.draws) != draws {
		t.Fatalf("%d pipelines and %d draws, want %d and %d", len(dev.descs), len(dev.draws), pipes, draws)
	}
}

// callIndex returns the position of line in calls, or -1.
func callIndex(calls []string, line string) int {
	return slices.Index(calls, line)
}

// countCalls returns how many entries of calls equal line.
func countCalls(calls []string, line string) int {
	n := 0
	for _, c := range calls {
		if c == line {
			n++
		}
	}
	return n
}

// texName returns the name of a fake texture, and fails the test for any other texture.
func texName(t *testing.T, tex gpu3d.Texture) string {
	t.Helper()
	ft, ok := tex.(*fakeTexture)
	if !ok {
		t.Fatalf("texture is %T, want *fakeTexture", tex)
	}
	return ft.name
}

// bufName returns the name of a fake buffer, and fails the test for any other buffer.
func bufName(t *testing.T, b gpu3d.Buffer) string {
	t.Helper()
	fb, ok := b.(*fakeBuffer)
	if !ok {
		t.Fatalf("buffer is %T, want *fakeBuffer", b)
	}
	return fb.name
}

// pipeName returns the name of a fake pipeline, and fails the test for any other pipeline.
func pipeName(t *testing.T, p gpu3d.Pipeline) string {
	t.Helper()
	dp, ok := p.(*drawPipeline)
	if !ok {
		t.Fatalf("pipeline is %T, want *drawPipeline", p)
	}
	return dp.name
}

// blendTarget returns the S2 word of a render target: the enable bit, the SRC and DST factors for
// color and alpha, and the write mask.
func blendTarget(enable bool, src, dst, mask uint32) uint32 {
	w := mask<<27 | src<<4 | dst<<9 | src<<17 | dst<<22
	if enable {
		w |= 1
	}
	return w
}

// bindObjCmd returns BIND_OBJECT of handle with the object type obj.
func bindObjCmd(obj uint8, handle uint32) []uint32 {
	return cmdWords(proto.CmdBindObject, obj, handle)
}

// bindStageCmd returns BIND_SHADER of handle to stage.
func bindStageCmd(handle, stage uint32) []uint32 {
	return cmdWords(proto.CmdBindShader, 0, handle, stage)
}

// shaderCmd returns CREATE_OBJECT of a complete SHADER with the TGSI text.
func shaderCmd(handle, stage uint32, text string) []uint32 {
	b := append([]byte(text), 0)
	return cmdWords(proto.CmdCreateObject, proto.ObjectShader,
		shaderWords(handle, stage, uint32(len(b)), packBytes(b))...)
}

// rasterizerCmd returns CREATE_OBJECT of a RASTERIZER with the first state word s0 and zero words after it.
func rasterizerCmd(handle, s0 uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectRasterizer, handle, s0, 0, 0, 0, 0, 0, 0, 0)
}

// blendCmd returns CREATE_OBJECT of a BLEND with the state word s0 and the target words. Missing
// targets are zero.
func blendCmd(handle, s0 uint32, targets ...uint32) []uint32 {
	words := []uint32{handle, s0, 0}
	for i := range 8 {
		t := uint32(0)
		if i < len(targets) {
			t = targets[i]
		}
		words = append(words, t)
	}
	return cmdWords(proto.CmdCreateObject, proto.ObjectBlend, words...)
}

// dsaDepthLessWrite is the S0 word of a DSA with the depth test on, the depth write on, and the function LESS.
const dsaDepthLessWrite = 1 | 1<<1 | 1<<2

// dsaCmd returns CREATE_OBJECT of a DSA with the words s0 and s1, and zero words after them.
func dsaCmd(handle, s0, s1 uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectDSA, handle, s0, s1, 0, 0)
}

// vertexElementsCmd returns CREATE_OBJECT of VERTEX_ELEMENTS. Each element holds offset, divisor,
// buffer, and format.
func vertexElementsCmd(handle uint32, elems ...[4]uint32) []uint32 {
	args := []uint32{handle}
	for _, e := range elems {
		args = append(args, e[:]...)
	}
	return cmdWords(proto.CmdCreateObject, proto.ObjectVertexElements, args...)
}

// setVertexBuffersCmd returns SET_VERTEX_BUFFERS. Each binding holds stride, offset, and resource.
func setVertexBuffersCmd(bindings ...[3]uint32) []uint32 {
	args := []uint32{}
	for _, b := range bindings {
		args = append(args, b[:]...)
	}
	return cmdWords(proto.CmdSetVertexBuffers, 0, args...)
}

// setIndexBufferCmd returns SET_INDEX_BUFFER with the words args.
func setIndexBufferCmd(args ...uint32) []uint32 {
	return cmdWords(proto.CmdSetIndexBuffer, 0, args...)
}

// setConstantCmd returns SET_CONSTANT_BUFFER with the stage, the index, and the data words.
func setConstantCmd(stage, index uint32, data ...uint32) []uint32 {
	return cmdWords(proto.CmdSetConstantBuffer, 0, append([]uint32{stage, index}, data...)...)
}

// viewportCmd returns SET_VIEWPORT_STATE for viewport 0 with the six values scale x, y, z and
// translate x, y, z.
func viewportCmd(vals ...float32) []uint32 {
	return cmdWords(proto.CmdSetViewportState, 0, append([]uint32{0}, floatWords(vals...)...)...)
}

// scissorCmd returns SET_SCISSOR_STATE for scissor 0.
func scissorCmd(minX, minY, maxX, maxY uint32) []uint32 {
	return cmdWords(proto.CmdSetScissorState, 0, 0, minX|minY<<16, maxX|maxY<<16)
}

// drawCmd returns DRAW_VBO with the words args.
func drawCmd(args ...uint32) []uint32 {
	return cmdWords(proto.CmdDrawVBO, 0, args...)
}

// plainDraw returns a non-indexed draw of count triangle vertices from vertex 0.
func plainDraw(count uint32) []uint32 {
	return drawCmd(0, count, 4, 0, 1, 0, 0, 0, 0, 0, 0, 0) // mode 4 is triangles
}

// indexedDraw returns an indexed draw of count indexes with the index bias.
func indexedDraw(count uint32, bias int32) []uint32 {
	return drawCmd(0, count, 4, 1, 1, uint32(bias), 0, 0, 0, 0, 0, 0)
}

// putBytes writes data to the transfer x and fails the test on an error.
func putBytes(t *testing.T, dec *Decoder, x vtest.Transfer, data []byte) {
	t.Helper()
	if err := dec.Put(x, data); err != nil {
		t.Fatalf("put: %v", err)
	}
}

// drawGroup is one SUBMIT_CMD of the fixture. The tests omit a group by its name.
type drawGroup struct {
	name  string
	words []uint32
}

// drawGroups returns the state of the fixture, in the order of submission. It binds a 64 x 64
// RGBA8 target, the shader pair drawVS and drawFS, a triangle layout, and a full viewport.
func drawGroups() []drawGroup {
	return []drawGroup{
		{"color", flat(surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 1))},
		{"vs", flat(shaderCmd(2, proto.StageVertex, drawVS), bindStageCmd(2, proto.StageVertex))},
		{"fs", flat(shaderCmd(3, proto.StageFragment, drawFS), bindStageCmd(3, proto.StageFragment))},
		{"ve", flat(vertexElementsCmd(5,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float}),
			bindObjCmd(proto.ObjectVertexElements, 5))},
		{"rs", flat(rasterizerCmd(4, 0), bindObjCmd(proto.ObjectRasterizer, 4))},
		{"blend", flat(blendCmd(6, 0, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 6))},
		{"dsa", flat(dsaCmd(7, 0, 0), bindObjCmd(proto.ObjectDSA, 7))},
		{"viewport", viewportCmd(32, 32, 0.5, 32, 32, 0.5)},
		{"vb", setVertexBuffersCmd([3]uint32{24, 0, 2})},
	}
}

// newDrawFixture returns a decoder on a draw device. It creates the texture 1 and the buffers 2
// and 3, and it submits each state group of drawGroups except the group named skip. The buffer 3 holds
// the byte 1 in each place, so its indexes are 257 in 2 bytes and 16843009 in 4 bytes.
func newDrawFixture(t *testing.T, skip string) (*Decoder, *drawDevice) {
	t.Helper()
	dev := newDrawDevice()
	dec := newDecoder(dev)
	t.Cleanup(dec.Close)
	mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, dec, bufArgs(2, 96))
	mustCreateResource(t, dec, bufArgs(3, 32))
	putBytes(t, dec, bufBox(3, 0, 32), bytes.Repeat([]byte{1}, 32))
	for _, g := range drawGroups() {
		if g.name != skip {
			mustSubmit(t, dec, g.words)
		}
	}
	return dec, dev
}

// wantBaseCall fails the test unless call is the draw of plainDraw(3) on the fixture.
func wantBaseCall(t *testing.T, call gpu3d.DrawCall) {
	t.Helper()
	if got := texName(t, call.Target); got != "texture1" {
		t.Errorf("target %s, want texture1", got)
	}
	if got := pipeName(t, call.Pipeline); got != "pipeline1" {
		t.Errorf("pipeline %s, want pipeline1", got)
	}
	if len(call.VertexBuffers) != 1 || bufName(t, call.VertexBuffers[0].Buffer) != "buffer1" ||
		call.VertexBuffers[0].Stride != 24 || call.VertexBuffers[0].Offset != 0 {
		t.Errorf("vertex buffers %+v, want one of buffer1 with stride 24", call.VertexBuffers)
	}
	if call.IndexBuffer != nil || call.IndexSize != 0 || call.IndexOffset != 0 || call.BaseVertex != 0 {
		t.Errorf("index fields %v %d %d %d, want none", call.IndexBuffer, call.IndexSize, call.IndexOffset, call.BaseVertex)
	}
	if call.First != 0 || call.Count != 3 {
		t.Errorf("first %d count %d, want 0 and 3", call.First, call.Count)
	}
	if want := (gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}); call.Viewport != want {
		t.Errorf("viewport %+v, want %+v", call.Viewport, want)
	}
	if call.Scissor != (image.Rectangle{}) {
		t.Errorf("scissor %v, want zero", call.Scissor)
	}
	wantVS := append(make([]byte, 16), wordsToBytes(floatWords(-1, 1, 0, 0))...)
	if !bytes.Equal(call.VSConstants, wantVS) {
		t.Errorf("vertex constants % x, want % x", call.VSConstants, wantVS)
	}
	if !bytes.Equal(call.FSConstants, make([]byte, 16)) {
		t.Errorf("fragment constants % x, want 16 zero bytes", call.FSConstants)
	}
}

// drawSeeds returns submits with draw commands. FuzzDecoder uses them as seeds.
func drawSeeds() [][]uint32 {
	var state []uint32
	for _, g := range drawGroups() {
		state = append(state, g.words...)
	}
	return [][]uint32{
		flat(state, plainDraw(3)),
		flat(state, setIndexBufferCmd(3, 2, 4), indexedDraw(6, -1), setConstantCmd(0, 0, 1, 2, 3, 4)),
	}
}

// TestDrawTriangleSubmit replays the recorded triangle. The submit gives one pipeline and one draw.
func TestDrawTriangleSubmit(t *testing.T) {
	client, _ := splitRecording(t, limitedTriangle)
	dev := newDrawDevice()
	dec := newDecoder(dev)
	t.Cleanup(dec.Close)
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, dec); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	wantCounts(t, dev, 1, 1)

	desc := dev.descs[0]
	if desc.VertexEntry != "vs_main" || desc.FragmentEntry != "fs_main" || desc.VertexSource == "" || desc.FragmentSource == "" {
		t.Fatalf("entries %q and %q, HLSL sizes %d and %d", desc.VertexEntry, desc.FragmentEntry,
			len(desc.VertexSource), len(desc.FragmentSource))
	}
	wantAttrs := []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Offset: 0, Format: gpu3d.FormatRGB32F},
	}
	if !slices.Equal(desc.Attributes, wantAttrs) {
		t.Fatalf("attributes %+v, want %+v", desc.Attributes, wantAttrs)
	}
	if desc.Blend != (gpu3d.Blend{WriteMask: 15}) || desc.CullFace != 2 || desc.FrontCCW || desc.Scissor {
		t.Fatalf("blend %+v cull %d front %t scissor %t", desc.Blend, desc.CullFace, desc.FrontCCW, desc.Scissor)
	}

	call := dev.draws[0]
	if got := texName(t, call.Target); got != "texture1" {
		t.Errorf("target %s, want texture1", got)
	}
	if got := pipeName(t, call.Pipeline); got != "pipeline1" {
		t.Errorf("pipeline %s, want pipeline1", got)
	}
	if len(call.VertexBuffers) != 2 {
		t.Fatalf("%d vertex buffers, want 2", len(call.VertexBuffers))
	}
	for i, off := range []int{0, 8} {
		vb := call.VertexBuffers[i]
		if bufName(t, vb.Buffer) != "buffer1" || vb.Stride != 20 || vb.Offset != off {
			t.Errorf("vertex buffer %d: %s stride %d offset %d, want buffer1 stride 20 offset %d",
				i, bufName(t, vb.Buffer), vb.Stride, vb.Offset, off)
		}
	}
	if want := (gpu3d.Viewport{W: 64, H: 64, MaxZ: 1}); call.Viewport != want {
		t.Errorf("viewport %+v, want %+v", call.Viewport, want)
	}
	if call.IndexBuffer != nil || call.First != 0 || call.Count != 3 || call.BaseVertex != 0 {
		t.Errorf("draw fields %v %d %d, want no index, first 0, count 3", call.IndexBuffer, call.First, call.Count)
	}
	if call.Scissor != (image.Rectangle{}) {
		t.Errorf("scissor %v, want zero", call.Scissor)
	}
	wantVS := append(make([]byte, 16), wordsToBytes(floatWords(-1, 1, 0, 0))...)
	if !bytes.Equal(call.VSConstants, wantVS) {
		t.Errorf("vertex constants % x, want % x", call.VSConstants, wantVS)
	}
	if !bytes.Equal(call.FSConstants, make([]byte, 16)) {
		t.Errorf("fragment constants % x, want 16 zero bytes", call.FSConstants)
	}
}

// TestDrawBase verifies every field of the draw of the fixture.
func TestDrawBase(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	desc := dev.descs[0]
	wantAttrs := []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 0, Offset: 8, Format: gpu3d.FormatRGBA32F},
	}
	if desc.VertexEntry != "vs_main" || desc.FragmentEntry != "fs_main" || desc.VertexSource == "" || desc.FragmentSource == "" {
		t.Fatalf("entries %q and %q", desc.VertexEntry, desc.FragmentEntry)
	}
	if !slices.Equal(desc.Attributes, wantAttrs) {
		t.Fatalf("attributes %+v, want %+v", desc.Attributes, wantAttrs)
	}
	if desc.Blend != (gpu3d.Blend{WriteMask: 15}) || desc.CullFace != 0 || desc.FrontCCW || desc.Scissor {
		t.Fatalf("blend %+v cull %d front %t scissor %t", desc.Blend, desc.CullFace, desc.FrontCCW, desc.Scissor)
	}
	wantBaseCall(t, dev.draws[0])
}

// TestDrawViewportAndSign checks the viewport rectangle, the flip, and the depth change of each case.
func TestDrawViewportAndSign(t *testing.T) {
	cases := []struct {
		name string
		vp   [6]float32
		s0   uint32         // rasterizer state word 0
		want gpu3d.Viewport // Direct3D viewport
		sys  [2]float32     // flip and depth change
	}{
		{"positive sy", [6]float32{32, 32, 0.5, 32, 32, 0.5}, 0,
			gpu3d.Viewport{X: 0, Y: 0, W: 64, H: 64, MinZ: 0, MaxZ: 1}, [2]float32{-1, 1}},
		{"negative sy", [6]float32{32, -16, 0.5, 40, 24, 0.5}, 0,
			gpu3d.Viewport{X: 8, Y: 8, W: 64, H: 32, MinZ: 0, MaxZ: 1}, [2]float32{1, 1}},
		{"clip half z", [6]float32{32, 32, 1, 32, 32, 0}, 1 << 2,
			gpu3d.Viewport{X: 0, Y: 0, W: 64, H: 64, MinZ: 0, MaxZ: 1}, [2]float32{-1, 0}},
		{"negative sy and clip half z", [6]float32{32, -16, 1, 40, 24, 0}, 1 << 2,
			gpu3d.Viewport{X: 8, Y: 8, W: 64, H: 32, MinZ: 0, MaxZ: 1}, [2]float32{1, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, viewportCmd(c.vp[:]...))
			mustSubmit(t, dec, flat(rasterizerCmd(8, c.s0), bindObjCmd(proto.ObjectRasterizer, 8)))
			mustSubmit(t, dec, plainDraw(3))
			wantCounts(t, dev, 1, 1)
			call := dev.draws[0]
			if call.Viewport != c.want {
				t.Fatalf("viewport %+v, want %+v", call.Viewport, c.want)
			}
			wantVS := append(make([]byte, 16), wordsToBytes(floatWords(c.sys[0], c.sys[1], 0, 0))...)
			if !bytes.Equal(call.VSConstants, wantVS) {
				t.Fatalf("vertex constants % x, want % x", call.VSConstants, wantVS)
			}
		})
	}
}

// TestDrawViewportRefused checks that a viewport which gpu3d refuses is an error.
func TestDrawViewportRefused(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, viewportCmd(1e9, 32, 0.5, 1e9, 32, 0.5))
	err := dec.Submit(plainDraw(3))
	wantCommandErr(t, err, 0, "DRAW_VBO", "Viewport.W")
	wantCounts(t, dev, 0, 0)
}

// TestDrawConstants checks the bytes of the constants of each stage.
func TestDrawConstants(t *testing.T) {
	sys := wordsToBytes(floatWords(-1, 1, 0, 0))
	zeros := make([]byte, 16)
	data := []uint32{0x11111111, 0x22222222, 0x33333333, 0x44444444, 0x55555555, 0x66666666, 0x77777777, 0x88888888}
	first16 := wordsToBytes(data[:4])
	first8 := wordsToBytes(data[:2])

	t.Run("exact", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, setConstantCmd(0, 0, data[:4]...))
		mustSubmit(t, dec, plainDraw(3))
		if got, want := dev.draws[0].VSConstants, slices.Concat(first16, sys); !bytes.Equal(got, want) {
			t.Fatalf("vertex constants % x, want % x", got, want)
		}
	})
	t.Run("cut", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, setConstantCmd(0, 0, data...))
		mustSubmit(t, dec, plainDraw(3))
		if got, want := dev.draws[0].VSConstants, slices.Concat(first16, sys); !bytes.Equal(got, want) {
			t.Fatalf("vertex constants % x, want % x", got, want)
		}
	})
	t.Run("padded", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, setConstantCmd(0, 0, data[:2]...))
		mustSubmit(t, dec, plainDraw(3))
		want := slices.Concat(first8, zeros[:8], sys)
		if got := dev.draws[0].VSConstants; !bytes.Equal(got, want) {
			t.Fatalf("vertex constants % x, want % x", got, want)
		}
	})
	t.Run("removed", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, setConstantCmd(0, 0, data[:4]...))
		mustSubmit(t, dec, setConstantCmd(0, 0))
		mustSubmit(t, dec, plainDraw(3))
		if got, want := dev.draws[0].VSConstants, slices.Concat(zeros, sys); !bytes.Equal(got, want) {
			t.Fatalf("vertex constants % x, want % x", got, want)
		}
	})
	t.Run("fragment padded", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, setConstantCmd(1, 0, 0x11, 0x22))
		mustSubmit(t, dec, plainDraw(3))
		want := slices.Concat(wordsToBytes([]uint32{0x11, 0x22}), zeros[:8])
		if got := dev.draws[0].FSConstants; !bytes.Equal(got, want) {
			t.Fatalf("fragment constants % x, want % x", got, want)
		}
	})
}

// TestDrawConstantWords checks the words and the stage of SET_CONSTANT_BUFFER.
func TestDrawConstantWords(t *testing.T) {
	cases := []struct {
		name string
		cmd  []uint32
		text string // empty when the command is accepted
	}{
		{"one word", cmdWords(proto.CmdSetConstantBuffer, 0, 0), "got 1 words, want at least 2"},
		{"index 1", setConstantCmd(0, 1, 1), "constant buffer index 1, want 0"},
		{"stage 2 with data", setConstantCmd(2, 0, 1), "stage 2 takes no constants"},
		{"stage 2 without data", setConstantCmd(2, 0), ""},
		{"stage 5 without data", setConstantCmd(5, 0), ""},
		{"stage 6 without data", setConstantCmd(6, 0), "stage 6 is not in 0 to 5"},
		{"stage 6 with data", setConstantCmd(6, 0, 1), "stage 6 is not in 0 to 5"},
		{"too large", setConstantCmd(0, 0, make([]uint32, 16385)...), "constant data is 65540 bytes, the limit is 65536"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newDrawFixture(t, "")
			err := dec.Submit(c.cmd)
			if c.text == "" {
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				return
			}
			wantCommandErr(t, err, 0, "SET_CONSTANT_BUFFER", c.text)
		})
	}
}

// TestDrawScissor checks the scissor of each case: the cut, the empty cases, and the missing state.
func TestDrawScissor(t *testing.T) {
	cases := []struct {
		name    string
		on      bool // the rasterizer scissor bit
		set     bool // SET_SCISSOR_STATE before the draw
		r       [4]uint32
		want    image.Rectangle
		draws   int
		text    string // expected error text, empty for none
		scissor bool   // expected pipeline scissor flag
	}{
		{"inside", true, true, [4]uint32{1, 2, 5, 6}, image.Rect(1, 2, 5, 6), 1, "", true},
		{"cut to target", true, true, [4]uint32{0, 0, 100, 100}, image.Rect(0, 0, 64, 64), 1, "", true},
		{"inverted", true, true, [4]uint32{5, 5, 2, 2}, image.Rectangle{}, 0, "", true},
		{"empty", true, true, [4]uint32{3, 3, 3, 8}, image.Rectangle{}, 0, "", true},
		{"outside", true, true, [4]uint32{70, 70, 80, 80}, image.Rectangle{}, 0, "", true},
		{"not set", true, false, [4]uint32{}, image.Rectangle{}, 0, "no scissor state is set", true},
		{"off", false, true, [4]uint32{1, 2, 5, 6}, image.Rectangle{}, 1, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			var s0 uint32
			if c.on {
				s0 = 1 << 14
			}
			mustSubmit(t, dec, flat(rasterizerCmd(8, s0), bindObjCmd(proto.ObjectRasterizer, 8)))
			if c.set {
				mustSubmit(t, dec, scissorCmd(c.r[0], c.r[1], c.r[2], c.r[3]))
			}
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, boolInt(c.draws > 0), c.draws)
			if c.draws == 1 && (dev.draws[0].Scissor != c.want || dev.descs[0].Scissor != c.scissor) {
				t.Fatalf("scissor %v pipeline flag %t, want %v and %t",
					dev.draws[0].Scissor, dev.descs[0].Scissor, c.want, c.scissor)
			}
		})
	}
}

// boolInt returns 1 for true and 0 for false.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestDrawRasterizerRules checks the rasterizer bits that draw, skip, or refuse.
func TestDrawRasterizerRules(t *testing.T) {
	cases := []struct {
		name  string
		s0    uint32
		draws int
		text  string
	}{
		{"discard", 1 << 3, 0, ""},
		{"cull all", 3 << 8, 0, ""},
		{"cull front", 1 << 8, 1, ""},
		{"front ccw", 1 << 15, 1, ""},
		{"front fill", 1 << 10, 0, "front fill mode 1, want 0 (fill)"},
		{"back fill", 2 << 12, 0, "back fill mode 2, want 0 (fill)"},
		{"flat with generic input", 1, 1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, flat(rasterizerCmd(8, c.s0), bindObjCmd(proto.ObjectRasterizer, 8)))
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, boolInt(c.draws > 0), c.draws)
		})
	}
}

// TestDrawPolygonStateOfLinesAndPoints draws lines and points with a rasterizer state that changes
// polygons only. The state changes no pixel of a line or a point, so each draw runs.
func TestDrawPolygonStateOfLinesAndPoints(t *testing.T) {
	states := []struct {
		name string
		s0   uint32
	}{
		{"front fill", 1 << 10},
		{"back fill", 2 << 12},
		{"polygon stipple", 1 << rsPolyStippleBit},
		{"polygon offset", 1 << rsOffsetTriBit},
		{"both faces culled", 3 << 8},
	}
	for _, mode := range []uint32{drawPoints, drawLines} {
		for _, s := range states {
			t.Run(fmt.Sprintf("mode %d %s", mode, s.name), func(t *testing.T) {
				dec, dev := newDepthFixture(t, 64, 64, proto.BindDepthStencil)
				mustSubmit(t, dec, flat(rasterizerCmd(20, s.s0), bindObjCmd(proto.ObjectRasterizer, 20),
					dsaWordsCmd(8, 0x7, 0, 0), bindObjCmd(proto.ObjectDSA, 8),
					drawCmd(0, 2, mode, 0, 1, 0, 0, 0, 0, 0, 0, 0)))
				wantCounts(t, dev, 1, 1)
				if got := dev.descs[0].CullFace; got != 0 {
					t.Errorf("cull face %d, want 0", got)
				}
				want := gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareLess}
				if got := dev.draws[0].DepthStencil; got != want {
					t.Errorf("depth and stencil %+v, want %+v", got, want)
				}
			})
		}
	}
}

// TestDrawPointSprite refuses points with a sprite coordinate word, because the decoder does not compute
// the coordinate. Lines and triangles have no sprite coordinate, so their draws run with the same word.
func TestDrawPointSprite(t *testing.T) {
	const generic8 = 1 << 8
	for _, c := range []struct {
		name string
		mode uint32
		text string
	}{
		{"points", drawPoints, "point sprite coordinate 0x100 is not supported"},
		{"lines", drawLines, ""},
		{"triangles", drawTriangles, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, flat(
				cmdWords(proto.CmdCreateObject, proto.ObjectRasterizer, 8, 0, 0, generic8, 0, 0, 0, 0, 0),
				bindObjCmd(proto.ObjectRasterizer, 8)))
			err := dec.Submit(drawCmd(0, 6, c.mode, 0, 1, 0, 0, 0, 0, 0, 0, 0))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				wantCounts(t, dev, 0, 0)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantCounts(t, dev, 1, 1)
		})
	}
}

// rasterizerWordsCmd returns CREATE_OBJECT RASTERIZER with S0, the point size, and the line width.
func rasterizerWordsCmd(handle, s0 uint32, size, width float32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectRasterizer, handle, s0, math.Float32bits(size), 0, 0, math.Float32bits(width), 0, 0, 0)
}

// TestDrawLineAndPointRules draws each topology with the rasterizer state of lines and points. The decoder
// refuses a state that changes the pixels of its own topology, and it ignores the state of another topology.
// The word driverS0 is S0 of the first RASTERIZER object of lines.stream, whose program writes gl_PointSize.
func TestDrawLineAndPointRules(t *testing.T) {
	const driverS0 = 0x210000c2
	for _, c := range []struct {
		name          string
		s0            uint32
		size, width   float32
		points, lines string // the error text for this topology, or empty when the draw runs
	}{
		{"driver default", driverS0, 1, 1, "", ""},
		{"line stipple", driverS0 | 1<<27, 1, 1, "", "line stipple is not supported"},
		{"last pixel", driverS0 | 1<<28, 1, 1, "", "the last pixel of a line is not supported"},
		{"wide line", driverS0, 1, 1.5, "", "line width 1.5 is not supported"},
		{"line width NaN", driverS0, 1, float32(math.NaN()), "", "line width NaN is not supported"},
		{"thin line", driverS0, 1, 0.5, "", ""},
		{"large point", driverS0 &^ (1 << 24), 1.5, 1, "point size 1.5 is not supported", ""},
		{"point size NaN", driverS0 &^ (1 << 24), float32(math.NaN()), 1, "point size NaN is not supported", ""},
		{"small point", driverS0 &^ (1 << 24), 0.5, 1, "", ""},
		{"size of the shader", driverS0, 8, 1, "", ""},
		{"smooth", driverS0 | 1<<23 | 1<<26, 1, 1, "", ""},
	} {
		for _, m := range []struct {
			name string
			mode uint32
			text string
		}{{"points", drawPoints, c.points}, {"lines", drawLines, c.lines}, {"triangles", drawTriangles, ""}} {
			t.Run(c.name+" "+m.name, func(t *testing.T) {
				dec, dev := newDrawFixture(t, "")
				mustSubmit(t, dec, flat(rasterizerWordsCmd(20, c.s0, c.size, c.width), bindObjCmd(proto.ObjectRasterizer, 20)))
				err := dec.Submit(drawCmd(0, 6, m.mode, 0, 1, 0, 0, 0, 0, 0, 0, 0))
				if m.text != "" {
					wantCommandErr(t, err, 0, "DRAW_VBO", m.text)
					wantCounts(t, dev, 0, 0)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				wantCounts(t, dev, 1, 1)
			})
		}
	}
}

// TestDrawStencilOfLinesAndPoints draws lines and points with a back stencil face that Direct3D 11 cannot
// combine with the front face. Only the front face applies to a line and a point, so each draw runs with it.
func TestDrawStencilOfLinesAndPoints(t *testing.T) {
	const front = 0x1fffe10f
	face := gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}
	want := gpu3d.DepthStencil{StencilTest: true, Front: face, Back: face, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 1}
	for _, mode := range []uint32{drawPoints, drawLines} {
		for _, c := range []struct {
			name        string
			s1, s2, ref uint32
			want        gpu3d.DepthStencil
		}{
			{"two references", front, front, 0x201, want},
			{"two value masks", front, front &^ (1 << 13), 0x101, want},
			{"two write masks", front, front &^ (1 << 21), 0x101, want},
			{"two functions", front, front &^ (7 << 1), 0x101, want},
			{"back without front", front &^ 1, front, 0x101, gpu3d.DepthStencil{}},
		} {
			t.Run(fmt.Sprintf("mode %d %s", mode, c.name), func(t *testing.T) {
				dec, dev := newDepthFixture(t, 64, 64, proto.BindDepthStencil)
				mustSubmit(t, dec, flat(dsaWordsCmd(8, 0, c.s1, c.s2), bindObjCmd(proto.ObjectDSA, 8), stencilRefCmd(c.ref),
					drawCmd(0, 2, mode, 0, 1, 0, 0, 0, 0, 0, 0, 0)))
				wantCounts(t, dev, 1, 1)
				if got := dev.draws[0].DepthStencil; got != c.want {
					t.Errorf("depth and stencil %+v, want %+v", got, c.want)
				}
			})
		}
	}
}

// TestDrawLineThenTriangle draws a line and then a triangle with one rasterizer state that culls front faces.
// The cull face does not apply to the line, so each draw has its own pipeline.
func TestDrawLineThenTriangle(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(rasterizerCmd(8, 1<<8), bindObjCmd(proto.ObjectRasterizer, 8),
		drawCmd(0, 2, drawLines, 0, 1, 0, 0, 0, 0, 0, 0, 0), plainDraw(3)))
	wantCounts(t, dev, 2, 2)
	if line, triangle := dev.descs[0].CullFace, dev.descs[1].CullFace; line != 0 || triangle != 1 {
		t.Fatalf("cull face of the line %d and of the triangle %d, want 0 and 1", line, triangle)
	}
}

// TestDrawRasterizerCullAndFront checks the cull face and the front face of the pipeline.
func TestDrawRasterizerCullAndFront(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(rasterizerCmd(8, 2<<8|1<<15), bindObjCmd(proto.ObjectRasterizer, 8)))
	mustSubmit(t, dec, plainDraw(3))
	if desc := dev.descs[0]; desc.CullFace != 2 || !desc.FrontCCW {
		t.Fatalf("cull %d front %t, want 2 and true", desc.CullFace, desc.FrontCCW)
	}
}

// TestDrawFlatShading checks that flat shading is an error only for a COLOR input of the fragment.
func TestDrawFlatShading(t *testing.T) {
	t.Run("generic input", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(rasterizerCmd(8, 1), bindObjCmd(proto.ObjectRasterizer, 8)))
		mustSubmit(t, dec, plainDraw(3))
		wantCounts(t, dev, 1, 1)
	})
	t.Run("color input", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(
			shaderCmd(9, proto.StageVertex, drawVSColor), bindStageCmd(9, proto.StageVertex),
			shaderCmd(10, proto.StageFragment, drawFSColor), bindStageCmd(10, proto.StageFragment),
			rasterizerCmd(8, 1), bindObjCmd(proto.ObjectRasterizer, 8)))
		err := dec.Submit(plainDraw(3))
		wantCommandErr(t, err, 0, "DRAW_VBO", "flat shading of a COLOR input is not supported")
		wantCounts(t, dev, 0, 0)
	})
}

// TestDrawBlendRules checks the logic op error and the blend state of target 0.
func TestDrawBlendRules(t *testing.T) {
	t.Run("logic op", func(t *testing.T) {
		dec, _ := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(blendCmd(8, 2, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 8)))
		wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "logic op is not supported")
	})
	t.Run("independent ignored", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(
			blendCmd(8, 1, blendTarget(false, 0, 0, 15), blendTarget(true, 3, 0x13, 15)),
			bindObjCmd(proto.ObjectBlend, 8)))
		mustSubmit(t, dec, plainDraw(3))
		if want := (gpu3d.Blend{WriteMask: 15}); dev.descs[0].Blend != want {
			t.Fatalf("blend %+v, want %+v", dev.descs[0].Blend, want)
		}
	})
	t.Run("target 0 enabled", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(blendCmd(8, 0, blendTarget(true, 3, 0x13, 15)), bindObjCmd(proto.ObjectBlend, 8)))
		mustSubmit(t, dec, plainDraw(3))
		want := gpu3d.Blend{Enable: true, SrcRGB: 3, DstRGB: 0x13, SrcA: 3, DstA: 0x13, WriteMask: 15}
		if dev.descs[0].Blend != want {
			t.Fatalf("blend %+v, want %+v", dev.descs[0].Blend, want)
		}
	})
}

// TestDrawDepthRules draws with a Z32_FLOAT depth record, which has no GPU object and no stencil bits.
// The depth test needs the record and is refused. The stencil test is off for the record, so the draw
// runs. The tests of the DSA do nothing without a depth surface.
func TestDrawDepthRules(t *testing.T) {
	cases := []struct {
		name  string
		depth bool // a depth surface is bound
		dsa   []uint32
		text  string
	}{
		{"depth test without surface", false, dsaCmd(8, 1, 0), ""},
		{"depth test with surface", true, dsaCmd(8, 1, 0), "depth record of format 18 has no GPU object"},
		{"stencil with surface", true, dsaCmd(8, 0, 1), ""},
		{"back stencil with surface", true, cmdWords(proto.CmdCreateObject, proto.ObjectDSA, 8, 0, 0, 1, 0),
			"back stencil test is on and the front one is off"},
		{"all off with surface", true, dsaCmd(8, 0, 0), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustCreateResource(t, dec, depthArgs(4, 64, 64))
			mustSubmit(t, dec, surfaceCmd(9, 4, proto.FormatZ32Float))
			if c.depth {
				mustSubmit(t, dec, framebufferCmd(9, 1))
			}
			mustSubmit(t, dec, flat(c.dsa, bindObjCmd(proto.ObjectDSA, 8)))
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
		})
	}
}

// TestDrawMissingState checks the error of each state that a draw needs, in the order of the checks.
func TestDrawMissingState(t *testing.T) {
	cases := []struct{ skip, text string }{
		{"color", "no color surface is set"},
		{"vs", "no vertex shader is bound"},
		{"fs", "no fragment shader is bound"},
		{"ve", "no vertex elements object is bound"},
		{"rs", "no rasterizer is bound"},
		{"blend", "no blend object is bound"},
		{"dsa", "no DSA object is bound"},
		{"viewport", "no viewport is set"},
		{"vb", "element 0 reads vertex buffer 0, which is not bound"},
	}
	for _, c := range cases {
		t.Run(c.skip, func(t *testing.T) {
			dec, dev := newDrawFixture(t, c.skip)
			wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", c.text)
			wantCounts(t, dev, 0, 0)
		})
	}
}

// elementsOf appends the BIND_OBJECT of a VERTEX_ELEMENTS command that creates the handle in its words.
func elementsOf(create []uint32) []uint32 {
	return flat(create, bindObjCmd(proto.ObjectVertexElements, create[1]))
}

// twoElementsCmd returns CREATE_OBJECT of VERTEX_ELEMENTS with the two inputs of drawVS in vertex buffer b.
func twoElementsCmd(handle, b uint32) []uint32 {
	return vertexElementsCmd(handle,
		[4]uint32{0, 0, b, proto.FormatR32G32Float},
		[4]uint32{8, 0, b, proto.FormatR32G32B32A32Float})
}

// TestDrawElementRules checks the vertex element and vertex buffer rules of a draw.
func TestDrawElementRules(t *testing.T) {
	cases := []struct {
		name  string
		setup []uint32
		text  string
	}{
		{"buffer not bound", elementsOf(twoElementsCmd(15, 1)), "element 0 reads vertex buffer 1, which is not bound"},
		{"unbound slot below a used slot", flat(setVertexBuffersCmd([3]uint32{24, 0, 0}, [3]uint32{24, 0, 2}),
			elementsOf(twoElementsCmd(15, 1))), "vertex buffer 0 is not bound"},
		{"unbound used slot", flat(setVertexBuffersCmd([3]uint32{24, 0, 0}),
			elementsOf(twoElementsCmd(15, 0))), "vertex buffer 0 is not bound"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newDrawFixture(t, "")
			mustSubmit(t, dec, c.setup)
			wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", c.text)
		})
	}
}

// TestDrawVertexBufferWords checks the words and limits of SET_VERTEX_BUFFERS.
func TestDrawVertexBufferWords(t *testing.T) {
	cases := []struct {
		name string
		cmd  []uint32
		text string
	}{
		{"two words", cmdWords(proto.CmdSetVertexBuffers, 0, 1, 2), "got 2 words, want 3 for each buffer"},
		{"seventeen buffers", setVertexBuffersCmd(make([][3]uint32, 17)...), "17 vertex buffers, the limit is 16"},
		{"stride", setVertexBuffersCmd([3]uint32{2049, 0, 2}), "buffer 0 stride 2049 is above 2048"},
		{"offset", setVertexBuffersCmd([3]uint32{24, 1<<28 + 1, 2}), "buffer 0 offset 268435457 is above 268435456"},
		{"limits", setVertexBuffersCmd([3]uint32{2048, 1 << 28, 2}), ""},
		{"sixteen buffers", setVertexBuffersCmd(make([][3]uint32, 16)...), ""},
		{"no buffers", cmdWords(proto.CmdSetVertexBuffers, 0), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newDrawFixture(t, "")
			err := dec.Submit(c.cmd)
			if c.text == "" {
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				return
			}
			wantCommandErr(t, err, 0, "SET_VERTEX_BUFFERS", c.text)
		})
	}
}

// TestDrawIndexBufferWords checks the words of SET_INDEX_BUFFER.
func TestDrawIndexBufferWords(t *testing.T) {
	cases := []struct {
		name string
		cmd  []uint32
		text string
	}{
		{"unbind", setIndexBufferCmd(0), ""},
		{"handle with one word", setIndexBufferCmd(3), "1 word with handle 3, want 0 to unbind"},
		{"two words", setIndexBufferCmd(3, 2), "got 2 words, want 1 or 3"},
		{"one byte index", setIndexBufferCmd(3, 1, 0), "1-byte indexes are not supported, want 2 or 4"},
		{"index size 3", setIndexBufferCmd(3, 3, 0), "index size 3, want 2 or 4"},
		{"index size 4", setIndexBufferCmd(3, 4, 8), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newDrawFixture(t, "")
			err := dec.Submit(c.cmd)
			if c.text == "" {
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				return
			}
			wantCommandErr(t, err, 0, "SET_INDEX_BUFFER", c.text)
		})
	}
}

// TestDrawIndexed checks the index buffer, the size, the offset, and the bias of an indexed draw.
func TestDrawIndexed(t *testing.T) {
	t.Run("size 2 offset 4 bias -1", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 4), indexedDraw(6, -1)))
		wantCounts(t, dev, 1, 1)
		call := dev.draws[0]
		if call.IndexBuffer == nil || call.IndexBuffer == call.VertexBuffers[0].Buffer {
			t.Fatalf("index buffer %v, want the buffer of resource 3", call.IndexBuffer)
		}
		if call.IndexSize != 2 || call.IndexOffset != 4 || call.BaseVertex != -1 || call.Count != 6 || call.First != 0 {
			t.Fatalf("size %d offset %d bias %d count %d first %d, want 2 4 -1 6 0",
				call.IndexSize, call.IndexOffset, call.BaseVertex, call.Count, call.First)
		}
	})
	t.Run("size 4 offset 8 bias 5", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(setIndexBufferCmd(3, 4, 8), indexedDraw(6, 5)))
		call := dev.draws[0]
		if call.IndexSize != 4 || call.IndexOffset != 8 || call.BaseVertex != 5 {
			t.Fatalf("size %d offset %d bias %d, want 4 8 5", call.IndexSize, call.IndexOffset, call.BaseVertex)
		}
	})
	t.Run("no index buffer", func(t *testing.T) {
		dec, _ := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 0), setIndexBufferCmd(0)))
		wantCommandErr(t, dec.Submit(indexedDraw(6, 0)), 0, "DRAW_VBO", "indexed draw has no index buffer")
	})
	t.Run("plain draw ignores the index buffer", func(t *testing.T) {
		dec, dev := newDrawFixture(t, "")
		mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 0), plainDraw(3)))
		if dev.draws[0].IndexBuffer != nil {
			t.Fatalf("index buffer %v, want nil for a draw without indexes", dev.draws[0].IndexBuffer)
		}
	})
}

// TestDrawCountWords checks the words of DRAW_VBO that the decoder refuses.
func TestDrawCountWords(t *testing.T) {
	cases := []struct {
		name string
		cmd  []uint32
		text string
	}{
		{"eleven words", cmdWords(proto.CmdDrawVBO, 0, make([]uint32, 11)...), "got 11 words, want 12 or 14"},
		{"mode 2", drawCmd(0, 3, 2, 0, 1, 0, 0, 0, 0, 0, 0, 0), "mode 2, want 0 (points), 1 (lines), or 4 (triangles)"},
		{"mode 5", drawCmd(0, 3, 5, 0, 1, 0, 0, 0, 0, 0, 0, 0), "mode 5, want 0 (points), 1 (lines), or 4 (triangles)"},
		{"indexed 2", drawCmd(0, 3, 4, 2, 1, 0, 0, 0, 0, 0, 0, 0), "indexed 2, want 0 or 1"},
		{"instances above the limit", drawCmd(0, 3, 4, 0, 65537, 0, 0, 0, 0, 0, 0, 0), "instance count 65537 is above 65536"},
		{"start instance", drawCmd(0, 3, 4, 0, 1, 0, 1, 0, 0, 0, 0, 0), "start instance 1, want 0"},
		{"primitive restart", drawCmd(0, 3, 4, 0, 1, 0, 0, 1, 0, 0, 0, 0), "primitive restart 1, want 0"},
		{"stream output count", drawCmd(0, 3, 4, 0, 1, 0, 0, 0, 0, 0, 0, 1), "count from stream output handle 1, want 0"},
		{"count too large", drawCmd(0, 1<<20+1, 4, 0, 1, 0, 0, 0, 0, 0, 0, 0), "count 1048577 is above 1048576"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			wantCommandErr(t, dec.Submit(c.cmd), 0, "DRAW_VBO", c.text)
			wantCounts(t, dev, 0, 0)
		})
	}
}

// TestDrawCountLimits checks the draws that the limits and ignored words accept.
func TestDrawCountLimits(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, drawCmd(0, 1<<20, 4, 0, 1, 0, 0, 0, 0, 99, 5, 0))
	wantCounts(t, dev, 1, 1)
	if dev.draws[0].Count != 1<<20 {
		t.Fatalf("count %d, want %d", dev.draws[0].Count, 1<<20)
	}
}

// TestDrawCountZero checks that a draw of zero vertices does nothing, even without state.
func TestDrawCountZero(t *testing.T) {
	dev := newDrawDevice()
	dec := newDecoder(dev)
	t.Cleanup(dec.Close)
	mustSubmit(t, dec, plainDraw(0))
	wantCounts(t, dev, 0, 0)
}

// TestDrawPipelineCache checks that a pipeline is reused for an equal key and rebuilt for each changed field.
func TestDrawPipelineCache(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 2)

	steps := []struct {
		name string
		cmd  []uint32
	}{
		{"vertex shader", flat(shaderCmd(11, proto.StageVertex, drawVS), bindStageCmd(11, proto.StageVertex))},
		{"fragment shader", flat(shaderCmd(12, proto.StageFragment, drawFS), bindStageCmd(12, proto.StageFragment))},
		{"vertex elements", flat(vertexElementsCmd(13,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR32G32B32Float}),
			bindObjCmd(proto.ObjectVertexElements, 13))},
		{"blend", flat(blendCmd(14, 0, blendTarget(true, 3, 0x13, 15)), bindObjCmd(proto.ObjectBlend, 14))},
		{"cull face", flat(rasterizerCmd(15, 1<<8), bindObjCmd(proto.ObjectRasterizer, 15))},
		{"front face", flat(rasterizerCmd(16, 1<<15), bindObjCmd(proto.ObjectRasterizer, 16))},
		{"scissor", flat(rasterizerCmd(17, 1<<14), bindObjCmd(proto.ObjectRasterizer, 17), scissorCmd(0, 0, 64, 64))},
	}
	for i, s := range steps {
		mustSubmit(t, dec, flat(s.cmd, plainDraw(3)))
		wantCounts(t, dev, 2+i, 3+i)
	}
	// Bind the first objects again. Their key is in the cache.
	mustSubmit(t, dec, flat(
		bindStageCmd(2, proto.StageVertex), bindStageCmd(3, proto.StageFragment),
		bindObjCmd(proto.ObjectVertexElements, 5), bindObjCmd(proto.ObjectBlend, 6),
		bindObjCmd(proto.ObjectRasterizer, 4), plainDraw(3)))
	wantCounts(t, dev, 8, 10)
}

// TestDrawPipelineLimit checks that the 257th pipeline closes the 256 cached ones.
func TestDrawPipelineLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3)) // pipeline 1
	for i := range 255 {             // pipelines 2 to 256
		h := uint32(100 + i)
		mustSubmit(t, dec, flat(shaderCmd(h, proto.StageVertex, drawVS), bindStageCmd(h, proto.StageVertex), plainDraw(3)))
	}
	if n := countCalls(dev.calls, "pipeline1 close"); n != 0 {
		t.Fatalf("pipeline 1 closed before the cache was full")
	}
	h := uint32(100 + 255)
	mustSubmit(t, dec, flat(shaderCmd(h, proto.StageVertex, drawVS), bindStageCmd(h, proto.StageVertex), plainDraw(3)))
	for n := 1; n <= 256; n++ {
		if c := countCalls(dev.calls, fmt.Sprintf("pipeline%d close", n)); c != 1 {
			t.Fatalf("pipeline %d closed %d times after the 257th state, want 1", n, c)
		}
	}
	if n := countCalls(dev.calls, "pipeline257 close"); n != 0 {
		t.Fatalf("pipeline 257 closed before Close")
	}
	dec.Close()
	if n := countCalls(dev.calls, "pipeline257 close"); n != 1 {
		t.Fatalf("pipeline 257 closed %d times by Close, want 1", n)
	}
}

// countStages returns the count of the shader stages that naga translates until the test ends.
func countStages(t *testing.T) *int {
	t.Helper()
	stages := new(int)
	saved := nagaTranslate
	t.Cleanup(func() { nagaTranslate = saved })
	nagaTranslate = func(src string, stage ir.ShaderStage, entry string) (string, map[string]string, error) {
		*stages++
		return saved(src, stage, entry)
	}
	return stages
}

// TestDrawTranslatesPairOnce draws two times with each of 300 blend objects, which is more than the pipeline
// cache holds. Each draw needs a new pipeline, but all of them use one shader pair.
func TestDrawTranslatesPairOnce(t *testing.T) {
	stages := countStages(t)
	const blends = maxPipelines + 44
	dec, dev := newDrawFixture(t, "")
	for i := range uint32(blends) {
		// The factors and the mask differ, so each blend object is another pipeline key.
		mustSubmit(t, dec, blendCmd(100+i, 0, blendTarget(true, 1+i%5, 0x11+i/5%5, 1+i/25)))
	}
	for range 2 {
		for i := range uint32(blends) {
			mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectBlend, 100+i), plainDraw(3)))
		}
	}
	wantCounts(t, dev, 2*blends, 2*blends)
	if *stages != 2 {
		t.Errorf("%d stages translated, want 2", *stages)
	}
	first := dev.descs[0]
	for i, d := range dev.descs {
		if d.VertexSource != first.VertexSource || d.FragmentSource != first.FragmentSource ||
			d.VertexEntry != first.VertexEntry || d.FragmentEntry != first.FragmentEntry {
			t.Fatalf("pipeline %d has another text than the first one", i)
		}
	}
}

// TestDrawUnreadElements draws with elements that the vertex shader does not read. Their input types are not a
// part of the shader text, so all draws use one shader pair.
func TestDrawUnreadElements(t *testing.T) {
	stages := countStages(t)
	dec, dev := newDrawFixture(t, "")
	for i := range uint32(4) {
		list := [][4]uint32{{0, 0, 0, proto.FormatR32G32Float}, {8, 0, 0, proto.FormatR32G32B32A32Float}}
		for b := range 2 {
			format := uint32(proto.FormatR32Float)
			if i>>b&1 != 0 {
				format = proto.FormatR16G16Uscaled
			}
			list = append(list, [4]uint32{0, 0, 0, format})
		}
		mustSubmit(t, dec, flat(vertexElementsCmd(200+i, list...), bindObjCmd(proto.ObjectVertexElements, 200+i), plainDraw(3)))
	}
	wantCounts(t, dev, 4, 4)
	if *stages != 2 {
		t.Errorf("%d stages translated, want 2", *stages)
	}
}

// TestDrawLargePairs draws in one submit with 10 large shader pairs and 27 blend objects. Each draw needs a new
// pipeline, and the shader changes with each draw.
func TestDrawLargePairs(t *testing.T) {
	stages := countStages(t)
	dec, dev := newDrawFixture(t, "")
	const shaders, blends = 10, 27
	for s := range uint32(shaders) {
		mustSubmit(t, dec, shaderCmd(200+s, proto.StageVertex, bigVertexText()))
	}
	for i := range uint32(blends) {
		mustSubmit(t, dec, blendCmd(100+i, 0, blendTarget(true, 1+i%5, 0x11+i/5%5, 1+i/25)))
	}
	var words []uint32
	for i := range uint32(blends) {
		for s := range uint32(shaders) {
			words = append(words, flat(bindObjCmd(proto.ObjectBlend, 100+i), bindStageCmd(200+s, proto.StageVertex), plainDraw(3))...)
		}
	}
	mustSubmit(t, dec, words)
	wantCounts(t, dev, shaders*blends, shaders*blends)
	if *stages != 2*shaders {
		t.Errorf("%d stages translated, want %d", *stages, 2*shaders)
	}
}

// TestDrawPipelineErrorNotCached checks that a failed pipeline is not cached.
func TestDrawPipelineErrorNotCached(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	dev.fail["new-pipeline"] = true
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "pipeline: new-pipeline: fake failure")
	wantCounts(t, dev, 0, 0)
	dev.fail["new-pipeline"] = false
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
}

// TestDrawInvalidIndexSkipsPipelineCompile verifies that malformed index draws fail before shader
// translation or pipeline creation runs.
func TestDrawInvalidIndexSkipsPipelineCompile(t *testing.T) {
	stages := countStages(t)
	dec, dev := newDrawFixture(t, "")
	mustCreateResource(t, dec, bufArgs(4, 12))
	putBytes(t, dec, bufBox(4, 0, 12), []byte{0, 0, 1, 0, 2, 0, 0, 0, 0, 0, 0, 0})
	mustSubmit(t, dec, cmdWords(proto.CmdSetIndexBuffer, 0, 4, 2, 0))

	wantCommandErr(t, dec.Submit(indexedDraw(3, -1)), 0, "DRAW_VBO", "index 0 plus the index bias -1 is below 0")
	wantCounts(t, dev, 0, 0)
	if *stages != 0 {
		t.Errorf("%d stages translated on invalid indexed draw, want 0", *stages)
	}
}

// TestDrawDestroyKeepsPipeline checks that a destroyed shader keeps its pipeline until the cache closes it.
func TestDrawDestroyKeepsPipeline(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	mustSubmit(t, dec, cmdWords(proto.CmdDestroyObject, proto.ObjectShader, 2))
	if n := countCalls(dev.calls, "pipeline1 close"); n != 0 {
		t.Fatalf("pipeline 1 closed by DESTROY_OBJECT")
	}
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "no vertex shader is bound")
}

// TestDrawCloseClosesPipelines checks that Close closes the pipelines before the resources.
func TestDrawCloseClosesPipelines(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	dec.Close()
	dec.Close()
	pipe := callIndex(dev.calls, "pipeline1 close")
	tex := callIndex(dev.calls, "texture1 close")
	if pipe < 0 || tex < 0 || pipe > tex {
		t.Fatalf("calls %q: want pipeline1 closed before texture1", dev.calls)
	}
	if n := countCalls(dev.calls, "pipeline1 close"); n != 1 {
		t.Fatalf("pipeline 1 closed %d times, want 1", n)
	}
	if callIndex(dev.calls, "device close") >= 0 {
		t.Fatalf("Close closed the device")
	}
}

// TestDrawErrorsKeepConnection checks that a failed Submit leaves a decoder that closes cleanly.
func TestDrawErrorsKeepConnection(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(3))
	wantCommandErr(t, dec.Submit(drawCmd(0, 3, 5, 0, 1, 0, 0, 0, 0, 0, 0, 0)), 0, "DRAW_VBO", "mode 5")
	dec.Close()
	if callIndex(dev.calls, "pipeline1 close") < 0 || callIndex(dev.calls, "texture1 close") < 0 {
		t.Fatalf("calls %q: want the pipeline and the texture closed", dev.calls)
	}
	if err := dec.Submit(plainDraw(3)); err == nil {
		t.Fatal("Submit after Close: no error")
	}
}

// TestDrawSeedsReplay runs the seeds of the fuzz test on the draw device. Each seed must run without a panic.
func TestDrawSeedsReplay(t *testing.T) {
	for i, words := range drawSeeds() {
		dev := newDrawDevice()
		dec := newDecoder(dev)
		mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
		mustCreateResource(t, dec, bufArgs(2, 96))
		mustCreateResource(t, dec, bufArgs(3, 12))
		if err := dec.Submit(words); err != nil && !strings.HasPrefix(err.Error(), "virgl: ") {
			t.Fatalf("seed %d: error %q has no virgl prefix", i, err)
		}
		dec.Close()
	}
}

// repeatDraws returns n DRAW_VBO commands of count vertices each.
func repeatDraws(n int, count uint32) []uint32 {
	var words []uint32
	for range n {
		words = append(words, plainDraw(count)...)
	}
	return words
}

// viewportSlotCmd returns SET_VIEWPORT_STATE for one viewport at slot with six values.
func viewportSlotCmd(slot uint32, vals ...float32) []uint32 {
	return cmdWords(proto.CmdSetViewportState, 0, append([]uint32{slot}, floatWords(vals...)...)...)
}

// scissorSlotCmd returns SET_SCISSOR_STATE for one scissor at slot.
func scissorSlotCmd(slot, minX, minY, maxX, maxY uint32) []uint32 {
	return cmdWords(proto.CmdSetScissorState, 0, slot, minX|minY<<16, maxX|maxY<<16)
}

// rasterizerS3Cmd returns CREATE_OBJECT of a RASTERIZER with the state words S0 and S3. The words
// S1, S2, and the words after S3 are zero.
func rasterizerS3Cmd(handle, s0, s3 uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectRasterizer, handle, s0, 0, 0, s3, 0, 0, 0, 0)
}

// setSampleMaskCmd returns SET_SAMPLE_MASK with the mask.
func setSampleMaskCmd(mask uint32) []uint32 {
	return cmdWords(proto.CmdSetSampleMask, 0, mask)
}

// TestDrawIndexedStartFolded checks the Mesa encoding of an indexed draw. Mesa sends start 6 and the index
// buffer offset 12 bytes, as scene.stream holds. The first vertex is 0, and start is ignored.
func TestDrawIndexedStartFolded(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 12), drawCmd(6, 6, 4, 1, 1, 0, 0, 0, 0, 0, 0, 0)))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if call.First != 0 || call.Count != 6 || call.IndexOffset != 12 || call.IndexSize != 2 {
		t.Fatalf("first %d count %d index offset %d size %d, want 0 6 12 2",
			call.First, call.Count, call.IndexOffset, call.IndexSize)
	}
}

// TestDrawNotIndexedStart checks that start is the first vertex of a draw without indexes.
func TestDrawNotIndexedStart(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, drawCmd(3, 3, 4, 0, 1, 0, 0, 0, 0, 0, 0, 0))
	wantCounts(t, dev, 1, 1)
	if call := dev.draws[0]; call.First != 3 || call.Count != 3 {
		t.Fatalf("first %d count %d, want 3 and 3", call.First, call.Count)
	}
}

// TestDrawVertexLimit checks the vertices of one draw. The limit is 1 << 20.
func TestDrawVertexLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, plainDraw(1<<20))
	wantCounts(t, dev, 1, 1)
	wantCommandErr(t, dec.Submit(plainDraw(1<<20+1)), 0, "DRAW_VBO", "count 1048577 is above 1048576")
}

// TestDrawSubmitVertexLimit checks the vertices of one submit. The limit is 1 << 24: 16 draws of
// 1 << 20 vertices are accepted, and a 17th draw is refused.
func TestDrawSubmitVertexLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, repeatDraws(16, 1<<20))
	wantCounts(t, dev, 1, 16)
	wantCommandErr(t, dec.Submit(repeatDraws(17, 1<<20)), 16, "DRAW_VBO",
		"submit has 17825792 vertices, the limit is 16777216")
}

// TestDrawSubmitDrawLimit checks the draws of one submit. The limit is 65536 draws.
func TestDrawSubmitDrawLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, repeatDraws(65536, 0))
	wantCounts(t, dev, 0, 0)
	wantCommandErr(t, dec.Submit(repeatDraws(65537, 0)), 65536, "DRAW_VBO",
		"submit has 65537 draws and clears, the limit is 65536")
}

// TestDrawSubmitLimitsReset checks that each submit starts its draw and vertex counts at zero.
func TestDrawSubmitLimitsReset(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, repeatDraws(65536, 0))
	mustSubmit(t, dec, repeatDraws(16, 1<<20))
	mustSubmit(t, dec, repeatDraws(16, 1<<20))
	wantCounts(t, dev, 1, 32)
}

// TestDrawFourteenWords checks that DRAW_VBO takes 12 or 14 words. Words 12 and 13 are ignored.
func TestDrawFourteenWords(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, cmdWords(proto.CmdDrawVBO, 0, 0, 3, 4, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7, 9))
	wantCounts(t, dev, 1, 1)
	if dev.draws[0].Count != 3 {
		t.Fatalf("count %d, want 3", dev.draws[0].Count)
	}
	for _, n := range []int{0, 11, 13, 15, 16} {
		want := fmt.Sprintf("got %d words, want 12 or 14", n)
		wantCommandErr(t, dec.Submit(cmdWords(proto.CmdDrawVBO, 0, make([]uint32, n)...)), 0, "DRAW_VBO", want)
	}
}

// TestDrawIgnoredCommands checks the word counts of SET_TESS_STATE and SET_FRAMEBUFFER_STATE_NO_ATTACH.
// Both commands are accepted and ignored.
func TestDrawIgnoredCommands(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, cmdWords(proto.CmdSetTessState, 0, 1, 2, 3, 4, 5, 6))
	mustSubmit(t, dec, cmdWords(proto.CmdSetFramebufferStateNoAttach, 0, 1, 2))
	wantCommandErr(t, dec.Submit(cmdWords(proto.CmdSetTessState, 0, 1, 2, 3, 4, 5)), 0,
		"SET_TESS_STATE", "got 5 words, want 6")
	wantCommandErr(t, dec.Submit(cmdWords(proto.CmdSetFramebufferStateNoAttach, 0, 1)), 0,
		"SET_FRAMEBUFFER_STATE_NO_ATTACH", "got 1 words, want 2")
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
}

// TestDrawNegativeXScale checks that a negative viewport x scale is an error at the draw.
func TestDrawNegativeXScale(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, viewportCmd(-32, 32, 0.5, 32, 32, 0.5))
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "viewport x scale -32 is not supported")
	wantCounts(t, dev, 0, 0)
}

// TestDrawBlendNormalized checks that draws with blending off share one pipeline, whatever the
// factors are. Only the write mask counts when blending is off.
func TestDrawBlendNormalized(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	cases := []struct {
		src, dst, mask uint32
	}{{1, 0, 15}, {3, 0x13, 15}, {4, 5, 15}, {3, 3, 7}}
	for i, c := range cases {
		h := uint32(20 + i)
		mustSubmit(t, dec, flat(
			blendCmd(h, 0, blendTarget(false, c.src, c.dst, c.mask)),
			bindObjCmd(proto.ObjectBlend, h),
			plainDraw(3)))
	}
	// The three draws with the write mask 15 share one pipeline. The write mask 7 needs a second one.
	wantCounts(t, dev, 2, 4)
	if want := (gpu3d.Blend{WriteMask: 15}); dev.descs[0].Blend != want {
		t.Fatalf("blend %+v, want %+v", dev.descs[0].Blend, want)
	}
	if want := (gpu3d.Blend{WriteMask: 7}); dev.descs[1].Blend != want {
		t.Fatalf("blend %+v, want %+v", dev.descs[1].Blend, want)
	}
}

// TestDrawPictureState checks the state that changes the picture. Each state is an error at the draw,
// and the error names the state.
func TestDrawPictureState(t *testing.T) {
	cases := []struct {
		name  string
		setup []uint32
		text  string
	}{
		{"alpha test", flat(dsaCmd(8, 1<<8, 0), bindObjCmd(proto.ObjectDSA, 8)), "alpha test is not supported"},
		{"polygon stipple", flat(rasterizerCmd(8, 1<<22), bindObjCmd(proto.ObjectRasterizer, 8)),
			"polygon stipple is not supported"},
		{"clip plane", flat(rasterizerS3Cmd(8, 0, 1<<24), bindObjCmd(proto.ObjectRasterizer, 8)),
			"clip plane is not supported"},
		{"sample mask", setSampleMaskCmd(0xfffffffe),
			"sample mask 0xfffffffe is not supported, the lowest bit must be 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, c.setup)
			wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", c.text)
			wantCounts(t, dev, 0, 0)
		})
	}
}

// TestDrawPictureStateOff checks that the picture state with its enable bits off does not refuse a draw.
func TestDrawPictureStateOff(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(
		dsaCmd(8, 1, 0), bindObjCmd(proto.ObjectDSA, 8),
		rasterizerS3Cmd(9, 0, 0xff<<16), bindObjCmd(proto.ObjectRasterizer, 9)))
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
}

// TestDrawSampleMask checks the sample mask. Without SET_SAMPLE_MASK the mask is all ones, and a mask
// whose lowest bit is 0 is an error at the draw.
func TestDrawSampleMask(t *testing.T) {
	cases := []struct {
		name  string
		setup []uint32
		text  string
	}{
		{"all ones", setSampleMaskCmd(0xffffffff), ""},
		{"lowest bit set", setSampleMaskCmd(1), ""},
		{"later mask wins", flat(setSampleMaskCmd(0xfffffffe), setSampleMaskCmd(3)), ""},
		{"lowest bit clear", setSampleMaskCmd(0xfffffffe),
			"sample mask 0xfffffffe is not supported, the lowest bit must be 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			mustSubmit(t, dec, c.setup)
			err := dec.Submit(plainDraw(3))
			if c.text != "" {
				wantCommandErr(t, err, 0, "DRAW_VBO", c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
		})
	}
	dec, _ := newDrawFixture(t, "")
	wantCommandErr(t, dec.Submit(cmdWords(proto.CmdSetSampleMask, 0, 1, 2)), 0, "SET_SAMPLE_MASK", "got 2 words, want 1")
}

// TestDrawSubContextState checks that the constants, the index buffer, and the scissor belong to the
// current sub-context. Sub-context 0 keeps no index buffer.
func TestDrawSubContextState(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, cmdWords(proto.CmdCreateSubCtx, 0, 1))
	mustSubmit(t, dec, cmdWords(proto.CmdSetSubCtx, 0, 1))
	for _, g := range drawGroups() {
		mustSubmit(t, dec, g.words)
	}
	mustSubmit(t, dec, flat(
		setConstantCmd(0, 0, floatWords(0.5, 0, 0, 0)...),
		setIndexBufferCmd(3, 2, 0),
		rasterizerCmd(8, 1<<14), bindObjCmd(proto.ObjectRasterizer, 8),
		scissorCmd(1, 2, 5, 6)))
	mustSubmit(t, dec, indexedDraw(3, 0))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if call.IndexBuffer == nil {
		t.Fatal("index buffer is nil, want the buffer of resource 3")
	}
	if call.Scissor != image.Rect(1, 2, 5, 6) {
		t.Fatalf("scissor %v, want (1,2)-(5,6)", call.Scissor)
	}
	if want := wordsToBytes(floatWords(0.5, 0, 0, 0)); !bytes.Equal(call.VSConstants[:16], want) {
		t.Fatalf("vertex constants % x, want % x", call.VSConstants[:16], want)
	}
	mustSubmit(t, dec, cmdWords(proto.CmdSetSubCtx, 0, 0))
	wantCommandErr(t, dec.Submit(indexedDraw(3, 0)), 0, "DRAW_VBO", "indexed draw has no index buffer")
}

// TestDrawSlotLimit checks the slot limit of the viewport and scissor states. Slot 15 holds one entry
// and is accepted. Slot 16 is refused.
func TestDrawSlotLimit(t *testing.T) {
	dec, _ := newDrawFixture(t, "")
	mustSubmit(t, dec, viewportSlotCmd(15, 32, 32, 0.5, 32, 32, 0.5))
	mustSubmit(t, dec, scissorSlotCmd(15, 0, 0, 8, 8))
	wantCommandErr(t, dec.Submit(viewportSlotCmd(16, 32, 32, 0.5, 32, 32, 0.5)), 0, "SET_VIEWPORT_STATE",
		"slot 16 with 1 entries is above the limit of 16 slots")
}

// TestDrawConstantLimit checks the constant data limit. 16384 words are 65536 bytes, which is accepted.
func TestDrawConstantLimit(t *testing.T) {
	dec, _ := newDrawFixture(t, "")
	mustSubmit(t, dec, setConstantCmd(0, 0, make([]uint32, 16384)...))
	wantCommandErr(t, dec.Submit(setConstantCmd(0, 0, make([]uint32, 16385)...)), 0, "SET_CONSTANT_BUFFER",
		"constant data is 65540 bytes, the limit is 65536")
}

// TestDrawConstantCounts checks that each stage gets the constants of its own shader. The vertex
// shader declares 3 vectors and the fragment shader declares 5.
func TestDrawConstantCounts(t *testing.T) {
	const vsText = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0..2]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
IMM[0] FLT32 {0, 1, 0, 0}
  0: ADD OUT[0].xy, IN[0].xyxx, CONST[2].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: MOV OUT[1], IN[1]
  4: END
`
	const fsText = `FRAG
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL CONST[0..4]
DCL OUT[0], COLOR
  0: MUL OUT[0], IN[0], CONST[4]
  1: END
`
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, flat(
		shaderCmd(9, proto.StageVertex, vsText), bindStageCmd(9, proto.StageVertex),
		shaderCmd(10, proto.StageFragment, fsText), bindStageCmd(10, proto.StageFragment)))
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if len(call.VSConstants) != 16*3+16 || len(call.FSConstants) != 16*5 {
		t.Fatalf("vertex constants %d bytes and fragment constants %d bytes, want 64 and 80",
			len(call.VSConstants), len(call.FSConstants))
	}
}

// TestDrawScissorTargetSize checks the scissor cut of a target that is 48 wide and 20 high.
func TestDrawScissorTargetSize(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustCreateResource(t, dec, texArgs(4, proto.FormatR8G8B8A8Unorm, 48, 20))
	mustSubmit(t, dec, flat(
		surfaceCmd(9, 4, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 9),
		rasterizerCmd(8, 1<<14), bindObjCmd(proto.ObjectRasterizer, 8),
		scissorCmd(0, 0, 100, 100)))
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	if got := dev.draws[0].Scissor; got != image.Rect(0, 0, 48, 20) {
		t.Fatalf("scissor %v, want (0,0)-(48,20)", got)
	}
}
