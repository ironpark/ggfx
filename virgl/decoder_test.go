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
	"image"
	"io"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// decoderRecordings lists the recordings that the decoder fuzz test takes its seeds from.
var decoderRecordings = []string{
	"testdata/clear.stream",
	"testdata/triangle.stream",
	"testdata/limited/clear.stream",
	"testdata/limited/triangle.stream",
	"testdata/limited/scene.stream",
	"testdata/limited/texture.stream",
}

// clearColor is the color of the recorded clear.
var clearColor = [4]float32{0.2, 0.4, 0.6, 1}

// fbState is the framebuffer state of a sub-context: the color 0 and depth handles.
type fbState = struct{ color, depth uint32 }

// cmdWords returns the words of one command. The header holds cmd, obj, and the count of args.
func cmdWords(cmd, obj uint8, args ...uint32) []uint32 {
	header := uint32(cmd) | uint32(obj)<<8 | uint32(len(args))<<16
	return append([]uint32{header}, args...)
}

// flat joins the words of several commands.
func flat(parts ...[]uint32) []uint32 {
	return slices.Concat(parts...)
}

// floatWords returns the bit patterns of v.
func floatWords(v ...float32) []uint32 {
	out := make([]uint32, len(v))
	for i, f := range v {
		out[i] = math.Float32bits(f)
	}
	return out
}

// surfaceCmd returns CREATE_OBJECT of a texture surface at level 0 and layer 0.
func surfaceCmd(handle, resource, format uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectSurface, handle, resource, format, 0, 0)
}

// framebufferCmd returns SET_FRAMEBUFFER_STATE with the depth handle and the color handles.
func framebufferCmd(depth uint32, colors ...uint32) []uint32 {
	args := append([]uint32{uint32(len(colors)), depth}, colors...)
	return cmdWords(proto.CmdSetFramebufferState, 0, args...)
}

// clearCmd returns CLEAR with the buffers word, the color, and zero depth and stencil words.
func clearCmd(buffers uint32, color [4]float32) []uint32 {
	args := append([]uint32{buffers}, floatWords(color[:]...)...)
	return cmdWords(proto.CmdClear, 0, append(args, 0, 0, 0)...)
}

// newDecoder returns the root decoder of a new family on dev. The capability sets come from the adapter name.
// The caller owns dev. Close does not close it. The family holds at most 64 open decoders.
func newDecoder(dev gpu3d.Device) *Decoder {
	return newRoot(dev, nil, defaultMaxDecoders)
}

// newFakeDecoder returns a decoder on a fake device. The test closes the decoder when it ends.
func newFakeDecoder(t *testing.T) (*Decoder, *fakeDevice) {
	t.Helper()
	dev := newFakeDevice()
	dec := newDecoder(dev)
	t.Cleanup(dec.Close)
	return dec, dev
}

// mustSubmit submits words and fails the test on an error.
func mustSubmit(t *testing.T, dec *Decoder, words []uint32) {
	t.Helper()
	if err := dec.Submit(words); err != nil {
		t.Fatalf("submit: %v", err)
	}
}

// mustCreateResource creates a resource and fails the test on an error.
func mustCreateResource(t *testing.T, dec *Decoder, a vtest.ResourceArgs) {
	t.Helper()
	if err := dec.CreateResource(a); err != nil {
		t.Fatalf("create resource %d: %v", a.Handle, err)
	}
}

// wantCommandErr fails the test unless err names the command at index and holds text.
// The error must have exactly one "virgl: " prefix.
func wantCommandErr(t *testing.T, err error, index int, cmd, text string) {
	t.Helper()
	prefix := fmt.Sprintf("virgl: command %d %s: ", index, cmd)
	if err == nil {
		t.Fatalf("error is nil, want %q with the text %q", prefix, text)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, prefix) || !strings.Contains(msg, text) || strings.Count(msg, "virgl: ") != 1 {
		t.Fatalf("error %q, want the prefix %q, one virgl prefix, and the text %q", msg, prefix, text)
	}
}

// wantFramebuffer fails the test unless the framebuffer of the current sub-context is want.
func wantFramebuffer(t *testing.T, dec *Decoder, want fbState) {
	t.Helper()
	if got := dec.ctx.cur().framebuffer; got != want {
		t.Fatalf("framebuffer %+v, want %+v", got, want)
	}
}

// wantViewport fails the test unless viewport 0 of the current sub-context is want.
func wantViewport(t *testing.T, dec *Decoder, want [6]float32) {
	t.Helper()
	if got := dec.ctx.cur().viewport; got != want {
		t.Fatalf("viewport %v, want %v", got, want)
	}
}

// wantScissor fails the test unless scissor 0 of the current sub-context is want and its flag is set.
func wantScissor(t *testing.T, dec *Decoder, want image.Rectangle, set bool) {
	t.Helper()
	sub := dec.ctx.cur()
	if sub.scissor != want || sub.scissorSet != set {
		t.Fatalf("scissor %v set %t, want %v set %t", sub.scissor, sub.scissorSet, want, set)
	}
}

// clearSetup returns a decoder whose color 0 is surface 1 on texture resource 1 of 64 x 64 RGBA texels.
func clearSetup(t *testing.T) (*Decoder, *fakeDevice) {
	t.Helper()
	dec, dev := newFakeDecoder(t)
	mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustSubmit(t, dec, flat(surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 1)))
	return dec, dev
}

// splitRecording returns the bytes of the client messages of a recording, and the server replies.
func splitRecording(tb testing.TB, path string) ([]byte, [][]byte) {
	tb.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		tb.Fatal(err)
	}
	var client []byte
	var replies [][]byte
	for _, m := range msgs {
		if m.Server {
			replies = append(replies, m.Data)
		} else {
			client = append(client, m.Data...)
		}
	}
	return client, replies
}

// wordsToBytes returns the little-endian bytes of words.
func wordsToBytes(words []uint32) []byte {
	b := make([]byte, 0, 4*len(words))
	for _, w := range words {
		b = binary.LittleEndian.AppendUint32(b, w)
	}
	return b
}

func TestDecoderCaps(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	v1, v2 := dec.Caps()
	if len(v1) != 308 || len(v2) != 1384 {
		t.Fatalf("caps lengths %d and %d, want 308 and 1384", len(v1), len(v2))
	}
	wantV1, wantV2 := Caps("fake")
	if !bytes.Equal(v1, wantV1) || !bytes.Equal(v2, wantV2) {
		t.Fatal("caps differ from Caps of the adapter")
	}
	v1[0] ^= 0xff
	v2[0] ^= 0xff
	again1, again2 := dec.Caps()
	if !bytes.Equal(again1, wantV1) || !bytes.Equal(again2, wantV2) {
		t.Fatal("Caps returns a slice that the caller changed")
	}
}

func TestDecoderFramebuffer(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	var setup []uint32
	for h := uint32(1); h <= 8; h++ {
		setup = append(setup, surfaceCmd(h, 1, proto.FormatR8G8B8A8Unorm)...)
	}
	setup = append(setup, cmdWords(proto.CmdCreateObject, proto.ObjectBlend, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)...)
	mustSubmit(t, dec, setup)

	// The depth handle is stored in the depth field, and color 0 is stored in the color field.
	mustSubmit(t, dec, framebufferCmd(2, 1))
	wantFramebuffer(t, dec, fbState{color: 1, depth: 2})
	mustSubmit(t, dec, framebufferCmd(4))
	wantFramebuffer(t, dec, fbState{color: 0, depth: 4})
	mustSubmit(t, dec, framebufferCmd(0, 1, 2, 3, 4, 5, 6, 7, 8))
	wantFramebuffer(t, dec, fbState{color: 1, depth: 0})

	rows := []struct {
		name string
		cmd  []uint32
		text string
	}{
		{"nine colors", cmdWords(proto.CmdSetFramebufferState, 0, 9, 0, 1, 1, 1, 1, 1, 1, 1, 1, 1), "9 color surfaces, the limit is 8"},
		{"count mismatch", cmdWords(proto.CmdSetFramebufferState, 0, 2, 0, 1), "got 3 words, want 4 for 2 color surfaces"},
		{"no words", cmdWords(proto.CmdSetFramebufferState, 0), "got 0 words, want at least 2"},
		{"unknown color", framebufferCmd(0, 1, 42), "SURFACE handle 42: unknown handle"},
		{"unknown depth", framebufferCmd(42), "SURFACE handle 42: unknown handle"},
		{"blend handle", framebufferCmd(0, 9), "SURFACE handle 9: the handle is a BLEND object"},
	}
	for _, r := range rows {
		err := dec.Submit(r.cmd)
		wantCommandErr(t, err, 0, "SET_FRAMEBUFFER_STATE", r.text)
		wantFramebuffer(t, dec, fbState{color: 1, depth: 0})
	}
}

func TestDecoderFramebufferSubContext(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	mustSubmit(t, dec, surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm))
	mustSubmit(t, dec, flat(cmdWords(proto.CmdCreateSubCtx, 0, 1), cmdWords(proto.CmdSetSubCtx, 0, 1)))
	// Surface 1 belongs to sub-context 0, so sub-context 1 does not know it.
	err := dec.Submit(framebufferCmd(0, 1))
	wantCommandErr(t, err, 0, "SET_FRAMEBUFFER_STATE", "SURFACE handle 1: unknown handle")
}

func TestDecoderViewport(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	vp0 := floatWords(1, 2, 3, 4, 5, 6)
	vp1 := floatWords(7, 8, 9, 10, 11, 12)
	mustSubmit(t, dec, cmdWords(proto.CmdSetViewportState, 0, flat([]uint32{0}, vp0, vp1)...))
	wantViewport(t, dec, [6]float32{1, 2, 3, 4, 5, 6})

	// A viewport at slot 1 leaves slot 0 unchanged.
	mustSubmit(t, dec, cmdWords(proto.CmdSetViewportState, 0, flat([]uint32{1}, floatWords(20, 21, 22, 23, 24, 25))...))
	wantViewport(t, dec, [6]float32{1, 2, 3, 4, 5, 6})

	nan := float32(math.NaN())
	inf := float32(math.Inf(1))
	rows := []struct {
		name string
		args []uint32
		text string
	}{
		{"no viewport", []uint32{0}, "got 1 words"},
		{"partial viewport", flat([]uint32{0}, floatWords(1, 2, 3)), "got 4 words"},
		{"slot 15 with two", flat([]uint32{15}, vp0, vp1), "is above the limit of 16 slots"},
		{"slot 16", flat([]uint32{16}, vp0), "is above the limit of 16 slots"},
		{"NaN scale", flat([]uint32{0}, floatWords(nan, 2, 3, 4, 5, 6)), "value 0 is not finite"},
		{"infinite value in slot 1", flat([]uint32{0}, vp0, floatWords(7, 8, 9, 10, 11, inf)), "value 11 is not finite"},
	}
	for _, r := range rows {
		err := dec.Submit(cmdWords(proto.CmdSetViewportState, 0, r.args...))
		wantCommandErr(t, err, 0, "SET_VIEWPORT_STATE", r.text)
		wantViewport(t, dec, [6]float32{1, 2, 3, 4, 5, 6})
	}
}

func TestDecoderScissor(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	pack := func(x, y uint32) uint32 { return x | y<<16 }
	mustSubmit(t, dec, cmdWords(proto.CmdSetScissorState, 0,
		0, pack(3, 5), pack(40, 50), pack(1, 1), pack(2, 2)))
	wantScissor(t, dec, image.Rect(3, 5, 40, 50), true)

	// A scissor at slot 2 leaves slot 0 unchanged.
	mustSubmit(t, dec, cmdWords(proto.CmdSetScissorState, 0, 2, pack(9, 9), pack(10, 10)))
	wantScissor(t, dec, image.Rect(3, 5, 40, 50), true)

	rows := []struct {
		name string
		args []uint32
		text string
	}{
		{"no scissor", []uint32{0}, "got 1 words"},
		{"odd words", []uint32{0, 1}, "got 2 words"},
		{"slot 15 with two", []uint32{15, 1, 2, 3, 4}, "is above the limit of 16 slots"},
		{"slot 16", []uint32{16, 1, 2}, "is above the limit of 16 slots"},
	}
	for _, r := range rows {
		err := dec.Submit(cmdWords(proto.CmdSetScissorState, 0, r.args...))
		wantCommandErr(t, err, 0, "SET_SCISSOR_STATE", r.text)
		wantScissor(t, dec, image.Rect(3, 5, 40, 50), true)
	}
}

func TestDecoderClearColor(t *testing.T) {
	dec, dev := clearSetup(t)
	// Bit 4 is PIPE_CLEAR_COLOR0.
	mustSubmit(t, dec, clearCmd(4, [4]float32{0.2, 0.4, 0.6, 1}))
	wantCalls(t, dev, rgbaTexture(64, 64), "texture1 clear [0.2 0.4 0.6 1]")
}

func TestDecoderClearBits(t *testing.T) {
	dec, dev := clearSetup(t)
	color := [4]float32{0.2, 0.4, 0.6, 1}
	// Depth (bit 0) and stencil (bit 1) need a depth surface, and the fixture has none. They do not clear color 0.
	mustSubmit(t, dec, clearCmd(1, color))
	mustSubmit(t, dec, clearCmd(2, color))
	mustSubmit(t, dec, clearCmd(0, color))
	wantCalls(t, dev, rgbaTexture(64, 64))
	mustSubmit(t, dec, clearCmd(1|2|4, color))
	wantCalls(t, dev, rgbaTexture(64, 64), "texture1 clear [0.2 0.4 0.6 1]")
}

func TestDecoderClearOrder(t *testing.T) {
	dec, dev := clearSetup(t)
	mustSubmit(t, dec, flat(clearCmd(4, [4]float32{1, 0, 0, 1}), clearCmd(4, [4]float32{0, 0, 1, 1})))
	wantCalls(t, dev, rgbaTexture(64, 64), "texture1 clear [1 0 0 1]", "texture1 clear [0 0 1 1]")
}

func TestDecoderClearNoColor(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	mustSubmit(t, dec, clearCmd(4, [4]float32{0.2, 0.4, 0.6, 1}))
	wantCalls(t, dev)
}

func TestDecoderClearNonFinite(t *testing.T) {
	nan := float32(math.NaN())
	inf := float32(math.Inf(1))
	rows := []struct {
		name  string
		color [4]float32
		text  string
	}{
		{"NaN in red", [4]float32{nan, 0, 0, 1}, "value 0 is not finite"},
		{"infinite alpha", [4]float32{0, 0, 0, inf}, "value 3 is not finite"},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			dec, dev := clearSetup(t)
			err := dec.Submit(clearCmd(4, r.color))
			wantCommandErr(t, err, 0, "CLEAR", r.text)
			wantCalls(t, dev, rgbaTexture(64, 64))
		})
		t.Run(r.name+" without a surface", func(t *testing.T) {
			dec, _ := newFakeDecoder(t)
			err := dec.Submit(clearCmd(4, r.color))
			wantCommandErr(t, err, 0, "CLEAR", r.text)
		})
	}
}

// clearSurfaceCase is one surface that CLEAR refuses, with the text of the error.
// The setup creates the resources of the surface.
type clearSurfaceCase struct {
	name  string
	setup func(*testing.T, *Decoder)
	surf  []uint32
	text  string
}

func TestDecoderClearSurfaceRules(t *testing.T) {
	rgba := uint32(proto.FormatR8G8B8A8Unorm)
	makeRGBA := func(tt *testing.T, d *Decoder) { mustCreateResource(tt, d, texArgs(1, rgba, 64, 64)) }
	cases := []clearSurfaceCase{
		{
			name:  "level 1",
			setup: makeRGBA,
			surf:  cmdWords(proto.CmdCreateObject, proto.ObjectSurface, 1, 1, rgba, 1, 0),
			text:  "level 1, want 0",
		},
		{
			name:  "layer 1",
			setup: makeRGBA,
			surf:  cmdWords(proto.CmdCreateObject, proto.ObjectSurface, 1, 1, rgba, 0, 1),
			text:  "layers 1, want 0",
		},
		{
			name:  "format of another color",
			setup: makeRGBA,
			surf:  surfaceCmd(1, 1, proto.FormatB8G8R8A8Unorm),
			text:  "does not match the resource format",
		},
		{
			name: "R8 texture",
			setup: func(tt *testing.T, d *Decoder) {
				mustCreateResource(tt, d, texArgs(1, proto.FormatR8Unorm, 8, 8))
			},
			surf: surfaceCmd(1, 1, proto.FormatR8Unorm),
			text: "format 64 is not a render target format",
		},
		{
			name: "R16G16B16A16_FLOAT texture",
			setup: func(tt *testing.T, d *Decoder) {
				mustCreateResource(tt, d, texArgs(1, proto.FormatR16G16B16A16Float, 8, 8))
			},
			surf: surfaceCmd(1, 1, proto.FormatR16G16B16A16Float),
			text: "format 94 is not a render target format",
		},
		{
			name: "depth record",
			setup: func(tt *testing.T, d *Decoder) {
				mustCreateResource(tt, d, depthArgs(1, 8, 8))
			},
			surf: surfaceCmd(1, 1, proto.FormatZ32Float),
			text: "depth record has no GPU object",
		},
		{
			name: "buffer",
			setup: func(tt *testing.T, d *Decoder) {
				mustCreateResource(tt, d, bufArgs(1, 16))
			},
			surf: surfaceCmd(1, 1, rgba),
			text: "not a color texture",
		},
		{
			name:  "unknown resource",
			setup: func(*testing.T, *Decoder) {},
			surf:  surfaceCmd(1, 9, rgba),
			text:  "resource 9: unknown handle",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newFakeDecoder(t)
			c.setup(t, dec)
			before := len(dev.calls)
			err := dec.Submit(flat(c.surf, framebufferCmd(0, 1), clearCmd(4, clearColor)))
			wantCommandErr(t, err, 2, "CLEAR", c.text)
			if len(dev.calls) != before {
				t.Fatalf("device calls %q after the error, want none", dev.calls[before:])
			}
		})
	}
}

func TestDecoderUnrefSurface(t *testing.T) {
	dec, dev := clearSetup(t)
	if err := dec.UnrefResource(1); err != nil {
		t.Fatal(err)
	}
	err := dec.Submit(clearCmd(4, clearColor))
	wantCommandErr(t, err, 0, "CLEAR", "resource 1: unknown handle")
	if _, ok := dec.ctx.cur().objects[1].(surfaceObject); !ok {
		t.Fatal("the surface object is gone after its resource was removed")
	}
	wantCalls(t, dev, rgbaTexture(64, 64), "texture1 close")
}

func TestDecoderNoOpCounts(t *testing.T) {
	rows := []struct {
		cmd uint8
		ok  []int
		bad []int
	}{
		{proto.CmdNop, []int{0, 3}, nil},
		{proto.CmdSetBlendColor, []int{4}, []int{3, 5}},
		{proto.CmdSetPolygonStipple, []int{32}, []int{31, 33}},
		{proto.CmdSetClipState, []int{32}, []int{31}},
		{proto.CmdSetSampleMask, []int{1}, []int{2}},
		{proto.CmdSetStreamoutTargets, []int{1}, []int{0, 2}},
		{proto.CmdSetMinSamples, []int{1}, []int{2}},
		{proto.CmdSetDebugFlags, []int{0, 7}, nil},
		{proto.CmdSetTweaks, []int{2}, []int{1, 3}},
		{proto.CmdLinkShader, []int{6}, []int{5, 7}},
	}
	dec, dev := newFakeDecoder(t)
	for _, r := range rows {
		name := proto.CmdName(r.cmd)
		for _, n := range r.ok {
			mustSubmit(t, dec, cmdWords(r.cmd, 0, make([]uint32, n)...))
		}
		for _, n := range r.bad {
			err := dec.Submit(cmdWords(r.cmd, 0, make([]uint32, n)...))
			wantCommandErr(t, err, 0, name, fmt.Sprintf("got %d words", n))
		}
	}
	wantCalls(t, dev)
}

func TestDecoderEndTransfers(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	// END_TRANSFERS ends the submit. The bad CLEAR and the sub-context after it do not run.
	words := flat(
		cmdWords(proto.CmdEndTransfers, 0, 9),
		cmdWords(proto.CmdClear, 0, 1, 2, 3),
		cmdWords(proto.CmdCreateSubCtx, 0, 9),
	)
	mustSubmit(t, dec, words)
	if _, ok := dec.ctx.subs[9]; ok {
		t.Fatal("sub-context 9 exists after END_TRANSFERS")
	}
	wantCalls(t, dev)
}

func TestDecoderStopsAtError(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	err := dec.Submit(flat(
		cmdWords(proto.CmdClear, 0, 1, 2, 3),
		cmdWords(proto.CmdCreateSubCtx, 0, 9),
	))
	wantCommandErr(t, err, 0, "CLEAR", "got 3 words, want 8")
	if _, ok := dec.ctx.subs[9]; ok {
		t.Fatal("sub-context 9 exists after a failed command")
	}
}

func TestDecoderErrorIndex(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	err := dec.Submit(flat(
		cmdWords(proto.CmdNop, 0),
		cmdWords(proto.CmdNop, 0),
		cmdWords(proto.CmdClear, 0, 1, 2, 3),
	))
	wantCommandErr(t, err, 2, "CLEAR", "got 3 words, want 8")
}

func TestDecoderHeaderTooLong(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	// The header of CLEAR announces 5 words, and 2 remain.
	err := dec.Submit([]uint32{uint32(proto.CmdClear) | 5<<16, 0, 0})
	wantCommandErr(t, err, 0, "CLEAR", "proto: CLEAR declares 5 words, 2 remain")
}

func TestDecoderZeroWords(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	mustSubmit(t, dec, nil)
	mustSubmit(t, dec, []uint32{})
	wantCalls(t, dev)
}

// repeatClears returns n CLEAR commands with a color bit, which clear color 0 when a surface is set.
func repeatClears(n int) []uint32 {
	var words []uint32
	for range n {
		words = append(words, clearCmd(4, [4]float32{})...)
	}
	return words
}

// TestDecoderClearCountsDraws checks that a CLEAR counts toward the draw limit of a submit. Draws and
// clears share the limit of maxSubmitDraws per submit, and each submit starts its count at zero.
func TestDecoderClearCountsDraws(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	mustSubmit(t, dec, repeatClears(maxSubmitDraws))
	wantCommandErr(t, dec.Submit(repeatClears(maxSubmitDraws+1)), maxSubmitDraws, "CLEAR",
		"submit has 65537 draws and clears, the limit is 65536")

	half := maxSubmitDraws / 2
	mustSubmit(t, dec, flat(repeatDraws(half, 0), repeatClears(half)))
	wantCommandErr(t, dec.Submit(flat(repeatDraws(half, 0), repeatClears(half+1))), maxSubmitDraws, "CLEAR",
		"submit has 65537 draws and clears, the limit is 65536")
}

func TestDecoderUnsupported(t *testing.T) {
	accepted := []uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 12, 13, 14, 15, 16, 18, 22, 23, 24, 25, 28, 29, 30, 31, 32, 33, 38, 41, 44, 46, 52}
	dec, _ := newFakeDecoder(t)
	for cmd := range 256 {
		if slices.Contains(accepted, uint8(cmd)) {
			continue
		}
		err := dec.Submit([]uint32{uint32(cmd)})
		wantCommandErr(t, err, 0, proto.CmdName(uint8(cmd)), "not supported")
	}
}

// TestDecoderErrorUnwrap verifies that the error of Submit wraps the error of the device. A caller uses it to
// tell a failure of the compiler from an error of the guest.
func TestDecoderErrorUnwrap(t *testing.T) {
	for _, c := range []struct {
		name  string
		cause error
	}{{"device error", errFake}, {"compiler not available", ErrCompilerUnavailable}} {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			dev.pipeErr = c.cause
			err := dec.Submit(plainDraw(3))
			wantCommandErr(t, err, 0, "DRAW_VBO", c.cause.Error())
			if !errors.Is(err, c.cause) {
				t.Fatalf("error %q does not wrap %q", err, c.cause)
			}
		})
	}
	dec, _ := newFakeDecoder(t)
	if err := dec.Submit(drawCmd(0, 3)); errors.Is(err, ErrCompilerUnavailable) {
		t.Fatalf("the guest error %q wraps ErrCompilerUnavailable", err)
	}
}

// TestDecoderFramebufferUnbind destroys the surfaces of the framebuffer. A later surface with the same
// handle must not become a part of the framebuffer without SET_FRAMEBUFFER_STATE.
func TestDecoderFramebufferUnbind(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustCreateResource(t, dec, depthTexArgs(4, 64, 64, proto.BindDepthStencil))
	mustCreateResource(t, dec, texArgs(5, proto.FormatR8G8B8A8Unorm, 64, 64))
	destroy := func(handle uint32) []uint32 {
		return cmdWords(proto.CmdDestroyObject, proto.ObjectSurface, handle)
	}
	mustSubmit(t, dec, flat(surfaceCmd(9, 4, proto.FormatS8UintZ24Unorm), surfaceCmd(20, 5, proto.FormatR8G8B8A8Unorm),
		framebufferCmd(9, 1), destroy(20)))
	wantFramebuffer(t, dec, fbState{color: 1, depth: 9})

	mustSubmit(t, dec, flat(destroy(9), surfaceCmd(9, 4, proto.FormatS8UintZ24Unorm)))
	wantFramebuffer(t, dec, fbState{color: 1})

	mustSubmit(t, dec, flat(destroy(1), surfaceCmd(1, 5, proto.FormatR8G8B8A8Unorm)))
	wantFramebuffer(t, dec, fbState{})
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "no color surface is set")
	wantCounts(t, dev, 0, 0)

	mustSubmit(t, dec, flat(framebufferCmd(0, 1), plainDraw(3)))
	wantCounts(t, dev, 1, 1)
}

func TestDecoderClose(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 8))
	dec.Close()
	dec.Close()
	// Close releases the texture once, and it does not close the device.
	wantCalls(t, dev, rgbaTexture(8, 8), "texture1 close")

	if err := dec.CreateResource(texArgs(2, proto.FormatR8G8B8A8Unorm, 8, 8)); err == nil {
		t.Fatal("CreateResource after Close: no error")
	}
	if err := dec.UnrefResource(1); err == nil {
		t.Fatal("UnrefResource after Close: no error")
	}
	if err := dec.Put(vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Size: 1}, []byte{0}); err == nil {
		t.Fatal("Put after Close: no error")
	}
	if _, err := dec.Get(vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Size: 4}); err == nil {
		t.Fatal("Get after Close: no error")
	}
	if err := dec.Submit(cmdWords(proto.CmdNop, 0)); err == nil {
		t.Fatal("Submit after Close: no error")
	}
	wantCalls(t, dev, rgbaTexture(8, 8), "texture1 close")
}

func TestDecoderRecordedClear(t *testing.T) {
	client, _ := splitRecording(t, limitedClear)
	dev := newFakeDevice()
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, newDecoder(dev)); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !slices.Contains(dev.calls, "texture1 clear [0.2 0.4 0.6 1]") {
		t.Fatalf("device calls %q have no clear of the recorded color", dev.calls)
	}
}

// FuzzDecoder runs arbitrary words through Submit on a fake device. Submit must not panic.
func FuzzDecoder(f *testing.F) {
	for _, path := range decoderRecordings {
		for _, words := range submitWords(f, path) {
			f.Add(wordsToBytes(words))
		}
	}
	for _, words := range append(drawSeeds(), textureSeeds()...) {
		f.Add(wordsToBytes(words))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		words, err := proto.Words(data[:len(data)&^3])
		if err != nil {
			t.Fatal(err)
		}
		dec := newDecoder(newDrawDevice())
		defer dec.Close()
		for _, a := range []vtest.ResourceArgs{
			texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64),
			bufArgs(2, 96),
			bufArgs(3, 12),
			texArgs(8, proto.FormatR8G8B8A8Unorm, 4, 4),
		} {
			if err := dec.CreateResource(a); err != nil {
				t.Fatal(err)
			}
		}
		err = dec.Submit(words)
		if err != nil && !strings.HasPrefix(err.Error(), "virgl: ") && !strings.Contains(err.Error(), "proto: ") {
			t.Fatalf("error %q has no virgl prefix and no proto text", err)
		}
	})
}
