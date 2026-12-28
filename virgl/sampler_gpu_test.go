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

//go:build windows || darwin || (linux && (amd64 || arm64))

package virgl

import (
	"bytes"
	"encoding/binary"
	"image"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Layout of the texture scene: a 64 x 64 target with a 4 x 4 grid of cells of 16 x 16 pixels.
const (
	textureSceneSide = 64
	textureCellSide  = 16
	textureSceneRead = textureSceneSide * textureSceneSide * 4 // TRANSFER_GET of the whole target
	linearTolerance  = 2                                       // largest difference of a linear cell, in 1/255
)

// linearCells lists the cells of the texture scene whose sampler blends texels, by column and row.
// Row 0 holds a linear clamp, row 1 a linear RGBA16F texture, row 2 a TXB minification with a linear
// min filter, and row 3 a TEX magnification with a linear mag filter. Every other cell samples the
// nearest texel or is empty.
var linearCells = map[image.Point]bool{{1, 0}: true, {3, 1}: true, {2, 2}: true, {0, 3}: true}

// verifyTextureReplies splits got into the replies of the texture scene. The pixel reply must pass
// verifyTextureScene. Every other reply must equal the recording, except the renderer field.
func verifyTextureReplies(t *testing.T, got []byte, want [][]byte, adapter string) {
	t.Helper()
	renderer := rendererName(adapter)
	pixels := 0
	for i, rec := range want {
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
			verifyTextureScene(t, reply, rec)
			pixels++
		default:
			t.Fatalf("reply %d: %d bytes, no reply of that size", i, len(rec))
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
	if pixels != 1 {
		t.Fatalf("%d pixel replies, want 1", pixels)
	}
}

// verifyTextureScene compares each pixel of the scene with the recording. A cell of linearCells may
// differ by linearTolerance in each channel, and every other pixel must be equal.
func verifyTextureScene(t *testing.T, got, want []byte) {
	t.Helper()
	bad := 0
	for i := 0; i < len(want); i += 4 {
		x, y := i/4%textureSceneSide, i/4/textureSceneSide
		tol := 0
		if linearCells[image.Pt(x/textureCellSide, y/textureCellSide)] {
			tol = linearTolerance
		}
		g, w := [4]byte(got[i:i+4]), [4]byte(want[i:i+4])
		if !closeTexel(g, w, tol) {
			bad++
			if bad <= 8 {
				t.Errorf("pixel (%d, %d) of cell (%d, %d) = %v, want %v with tolerance %d",
					x, y, x/textureCellSide, y/textureCellSide, g, w, tol)
			}
		}
	}
	if bad > 8 {
		t.Errorf("%d pixels differ in all", bad)
	}
}

// quadVertices returns two triangles that cover the target. Each vertex holds a position and the
// texture coordinate (u, v, 0, 1), with u and v from 0 to 1 over the target.
func quadVertices() []byte {
	var words []uint32
	for _, p := range [6][2]float32{{-1, -1}, {1, -1}, {1, 1}, {-1, -1}, {1, 1}, {-1, 1}} {
		words = append(words, floatWords(p[0], p[1], (p[0]+1)/2, (p[1]+1)/2, 0, 1)...)
	}
	return wordsToBytes(words)
}

// drawTexturedQuad draws a textured quad with texFS into the 8 x 8 RGBA8 target 1 and returns its
// pixels. The texture is resource a with the texels data, and the view has the swizzle word.
func drawTexturedQuad(t *testing.T, dec *Decoder, a vtest.ResourceArgs, data []byte, swizzle uint32) []byte {
	t.Helper()
	return drawTexturedSlots(t, dec, texFS, quadSlot{args: a, data: data, swizzle: swizzle, s0: nearestRepeatS0})
}

// quadSlot is the texture, the texels, the view swizzle word, and the sampler state of one fragment
// sampler slot. The state is the word S0 with no LOD bias, the LOD range 0 to 1000, and a zero border
// color. When state is not nil, it holds the eight words of the SAMPLER_STATE after the handle, and s0 is
// not used.
type quadSlot struct {
	args    vtest.ResourceArgs
	data    []byte
	swizzle uint32
	s0      uint32
	state   []uint32
}

// drawTexturedSlots draws a quad with the fragment shader fs into the 8 x 8 RGBA8 target 1 and
// returns its pixels. Slot k of the fragment stage gets a view of slots[k] and the sampler state of
// slots[k]. The rows of each texture follow LayoutOf.
func drawTexturedSlots(t *testing.T, dec *Decoder, fs string, slots ...quadSlot) []byte {
	t.Helper()
	mustSubmit(t, dec, texturedSlotsCmds(t, dec, fs, slots...))
	return readScene(t, dec)
}

// texturedSlotsCmds creates the target 1, the vertex buffer 2, and the texture of each slot, and returns
// the commands of the draw of drawTexturedSlots.
func texturedSlotsCmds(t *testing.T, dec *Decoder, fs string, slots ...quadSlot) []uint32 {
	t.Helper()
	mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 8))
	mustCreateResource(t, dec, bufArgs(2, 144))
	putBytes(t, dec, bufBox(2, 0, 144), quadVertices())
	var objects [][]uint32
	var views, states []uint32
	for k, s := range slots {
		mustCreateResource(t, dec, s.args)
		lay, err := LayoutOf(s.args)
		if err != nil {
			t.Fatal(err)
		}
		putBytes(t, dec, vtest.Transfer{Handle: s.args.Handle, W: s.args.Width, H: s.args.Height, D: 1, Stride: lay.Stride, Size: lay.LayerStride}, s.data)
		view, state := uint32(8+2*k), uint32(9+2*k)
		stateCmd := samplerStateCmd(state, s.s0, 0)
		if s.state != nil {
			stateCmd = cmdWords(proto.CmdCreateObject, proto.ObjectSamplerState, append([]uint32{state}, s.state...)...)
		}
		objects = append(objects, samplerViewCmd(view, s.args.Handle, s.args.Format, s.swizzle), stateCmd)
		views, states = append(views, view), append(states, state)
	}
	return flat(
		surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm),
		framebufferCmd(0, 1),
		clearCmd(4, [4]float32{0, 0, 0, 0}),
		shaderCmd(2, proto.StageVertex, drawVS), bindStageCmd(2, proto.StageVertex),
		shaderCmd(3, proto.StageFragment, fs), bindStageCmd(3, proto.StageFragment),
		blendCmd(4, 0, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 4),
		rasterizerCmd(5, 0), bindObjCmd(proto.ObjectRasterizer, 5),
		dsaCmd(6, 0, 0), bindObjCmd(proto.ObjectDSA, 6),
		vertexElementsCmd(7,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float}),
		bindObjCmd(proto.ObjectVertexElements, 7),
		viewportCmd(4, 4, 0.5, 4, 4, 0.5),
		setVertexBuffersCmd([3]uint32{24, 0, 2}),
		flat(objects...),
		setViewsCmd(1, 0, views...), bindSamplersCmd(1, 0, states...),
		plainDraw(6))
}

// quadTexel returns the texel of a 4 x 4 texture that pixel (x, y) of the 8 x 8 quad samples.
func quadTexel(x, y int) int { return y/2*4 + x/2 }

// eighths are the half-float bits of k/8 for the values of k that give no tie in a byte.
var eighths = []struct {
	half uint16
	b    byte // round(k/8*255)
}{{0, 0}, {0x3000, 32}, {0x3400, 64}, {0x3600, 96}, {0x3900, 159}, {0x3a00, 191}, {0x3b00, 223}, {0x3c00, 255}}

// TestTextureFormatsDraw puts R8 and R16G16B16A16_FLOAT texels with the rows of LayoutOf, reads them
// back, and draws them on each device.
func TestTextureFormatsDraw(t *testing.T) {
	t.Run("R8", func(t *testing.T) {
		forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
			dec := newDecoder(d)
			t.Cleanup(dec.Close)
			a := texArgs(4, proto.FormatR8Unorm, 4, 4)
			a.Bind = proto.BindSamplerView
			data := make([]byte, 16)
			for i := range data {
				data[i] = byte(10 + 15*i)
			}
			px := drawTexturedQuad(t, dec, a, data, 0xb20)
			wantImage(t, "R8 quad", px, 8, func(x, y int) [4]byte {
				return [4]byte{data[quadTexel(x, y)], 0, 0, 255}
			}, 0)
			wantRoundTrip(t, dec, a, data)
		})
	})
	t.Run("R16G16B16A16_FLOAT", func(t *testing.T) {
		forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
			dec := newDecoder(d)
			t.Cleanup(dec.Close)
			a := texArgs(4, proto.FormatR16G16B16A16Float, 4, 4)
			a.Bind = proto.BindSamplerView
			data := make([]byte, 0, 128)
			for i := range 16 {
				for _, k := range []int{i % 8, (i + 3) % 8, (i + 5) % 8, 7} {
					data = binary.LittleEndian.AppendUint16(data, eighths[k].half)
				}
			}
			px := drawTexturedQuad(t, dec, a, data, identitySwizzleWord)
			wantImage(t, "R16G16B16A16_FLOAT quad", px, 8, func(x, y int) [4]byte {
				i := quadTexel(x, y)
				return [4]byte{eighths[i%8].b, eighths[(i+3)%8].b, eighths[(i+5)%8].b, 255}
			}, 1)
			wantRoundTrip(t, dec, a, data)
		})
	})
}

// wantRoundTrip reads the texture a back with the rows of LayoutOf and fails unless it equals data.
func wantRoundTrip(t *testing.T, dec *Decoder, a vtest.ResourceArgs, data []byte) {
	t.Helper()
	lay, err := LayoutOf(a)
	if err != nil {
		t.Fatal(err)
	}
	got, err := dec.Get(vtest.Transfer{Handle: a.Handle, W: a.Width, H: a.Height, D: 1, Stride: lay.Stride, Size: lay.LayerStride})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("texels read back % x, want % x", got, data)
	}
}

// TestTextureSwizzleDraw draws an RGBA8 texture with a swizzle of each source on each device. It also
// draws an RGBX8 texture whose fourth byte is 0, which must read as alpha 1.
func TestTextureSwizzleDraw(t *testing.T) {
	data := make([]byte, 64)
	for i := range 16 {
		copy(data[4*i:], []byte{byte(16 * i), byte(255 - 16*i), byte(64 + 8*i), byte(100 + i)})
	}
	texel := func(x, y int) []byte { i := quadTexel(x, y); return data[4*i : 4*i+4] }
	cases := []struct {
		name    string
		format  uint32
		swizzle uint32
		want    func(x, y int) [4]byte
	}{
		{"identity", proto.FormatR8G8B8A8Unorm, identitySwizzleWord, func(x, y int) [4]byte { return [4]byte(texel(x, y)) }},
		{"b a zero one", proto.FormatR8G8B8A8Unorm, 2 | 3<<3 | 4<<6 | 5<<9, func(x, y int) [4]byte {
			c := texel(x, y)
			return [4]byte{c[2], c[3], 0, 255}
		}},
		{"alpha of the texture scene", proto.FormatR8G8B8A8Unorm, 0x724, func(x, y int) [4]byte { return [4]byte{0, 0, 0, texel(x, y)[3]} }},
		{"RGBX identity", proto.FormatR8G8B8X8Unorm, identitySwizzleWord, func(x, y int) [4]byte {
			c := texel(x, y)
			return [4]byte{c[0], c[1], c[2], 255}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
				dec := newDecoder(d)
				t.Cleanup(dec.Close)
				a := texArgs(4, c.format, 4, 4)
				px := drawTexturedQuad(t, dec, a, data, c.swizzle)
				wantImage(t, c.name, px, 8, c.want, 0)
			})
		})
	}
}

// unit1FS samples only unit 1.
const unit1FS = `FRAG
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[1]
DCL SVIEW[1], 2D, FLOAT
  0: TEX OUT[0], IN[0].xyyy, SAMP[1], 2D
  1: END
`

// twoUnitFS adds the samples of units 0 and 1, as the fragment shader of probe step 33 does.
const twoUnitFS = `FRAG
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SAMP[1]
DCL SVIEW[0], 2D, FLOAT
DCL SVIEW[1], 2D, FLOAT
DCL TEMP[0..1]
  0: TEX TEMP[0], IN[0].xyyy, SAMP[0], 2D
  1: TEX TEMP[1], IN[0].xyyy, SAMP[1], 2D
  2: ADD OUT[0], TEMP[0], TEMP[1]
  3: END
`

// TestTextureUnitDraw draws with sampler unit 1 on each device. Slot 0 holds another texture with the
// identity swizzle and a linear sampler. Slot 1 has a nearest sampler, and its view has the swizzle
// b, a, r, ONE. A draw that reads the view or the sampler of slot 0 for unit 1, or that puts the
// swizzle of unit 1 at another unit, gives other pixels. The texels of slot 0 are all equal, so the
// linear sampler of slot 0 reads them without a change.
func TestTextureUnitDraw(t *testing.T) {
	even, high := make([]byte, 64), make([]byte, 64)
	for i := range 16 {
		copy(even[4*i:], []byte{30, 20, 0, 0})
		copy(high[4*i:], []byte{byte(10 + i), byte(40 + 2*i), byte(80 + 3*i), byte(120 + 4*i)})
	}
	texel := func(p []byte, x, y int) []byte { i := quadTexel(x, y); return p[4*i : 4*i+4] }
	slots := []quadSlot{
		{args: texArgs(4, proto.FormatR8G8B8A8Unorm, 4, 4), data: even, swizzle: identitySwizzleWord, s0: linearClampS0},
		{args: texArgs(5, proto.FormatR8G8B8A8Unorm, 4, 4), data: high, swizzle: 2 | 3<<3 | 5<<9, s0: nearestRepeatS0}, // b, a, r, ONE
	}
	cases := []struct {
		name string
		fs   string
		want func(x, y int) [4]byte
	}{
		{"unit 1 only", unit1FS, func(x, y int) [4]byte {
			h := texel(high, x, y)
			return [4]byte{h[2], h[3], h[0], 255}
		}},
		// The sums stay below 256. Slot 0 has alpha 0, so the alpha is the ONE of unit 1.
		{"units 0 and 1", twoUnitFS, func(x, y int) [4]byte {
			h := texel(high, x, y)
			return [4]byte{even[0] + h[2], even[1] + h[3], even[2] + h[0], 255}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
				dec := newDecoder(d)
				t.Cleanup(dec.Close)
				wantImage(t, c.name, drawTexturedSlots(t, dec, c.fs, slots...), 8, c.want, 0)
			})
		})
	}
}
