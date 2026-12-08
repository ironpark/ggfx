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
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Expected texels of the scene. The target is BGRA8, so each texel holds the bytes B, G, R, A.
var (
	sceneClear  = [4]byte{255, 0, 0, 255}   // clear color (0, 0, 1, 1)
	sceneFirst  = [4]byte{128, 0, 128, 191} // after the red draw: (0.5, 0, 0.5, 0.75)
	sceneSecond = [4]byte{64, 128, 64, 159} // after the green draw over it: (0.25, 0.5, 0.25, 0.625)
)

// sceneExpect returns the expected texels. Rows 4 and 5 and columns 1 to 5 hold inner, and the
// clear color fills the rest.
func sceneExpect(inner [4]byte) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		if (y == 4 || y == 5) && x >= 1 && x <= 5 {
			return inner
		}
		return sceneClear
	}
}

// sceneVertices returns four vertices of the quad (-1, 0) to (1, 1). Each vertex holds a position
// and a color c.
func sceneVertices(c [4]float32) []byte {
	var words []uint32
	for _, p := range [4][2]float32{{-1, 0}, {1, 0}, {1, 1}, {-1, 1}} {
		words = append(words, floatWords(p[0], p[1], c[0], c[1], c[2], c[3])...)
	}
	return wordsToBytes(words)
}

// sceneIndices returns the indexes 1, 2, 3, 1, 3, 4. The index bias of the draw is -1.
func sceneIndices() []byte {
	var b []byte
	for _, i := range []uint16{1, 2, 3, 1, 3, 4} {
		b = binary.LittleEndian.AppendUint16(b, i)
	}
	return b
}

// putBytes writes data to the transfer x and fails the test on an error.
func putBytes(t *testing.T, dec *Decoder, x vtest.Transfer, data []byte) {
	t.Helper()
	if err := dec.Put(x, data); err != nil {
		t.Fatalf("put: %v", err)
	}
}

// setupScene creates an 8 x 8 BGRA8 target, a vertex buffer, and an index buffer. It binds the
// state of the scene: a clear to (0, 0, 1, 1), blending with SRC_ALPHA and INV_SRC_ALPHA, a
// scissor of columns 1 to 6, a viewport of the lower half with a negative y scale, and a constant
// that moves the quad by -0.5 in x.
func setupScene(t *testing.T, dec *Decoder, vertices []byte) {
	t.Helper()
	mustCreateResource(t, dec, texArgs(1, proto.FormatB8G8R8A8Unorm, 8, 8))
	mustCreateResource(t, dec, bufArgs(2, 96))
	mustCreateResource(t, dec, bufArgs(3, 12))
	putBytes(t, dec, bufBox(2, 0, 96), vertices)
	putBytes(t, dec, bufBox(3, 0, 12), sceneIndices())
	mustSubmit(t, dec, flat(
		surfaceCmd(1, 1, proto.FormatB8G8R8A8Unorm),
		framebufferCmd(0, 1),
		clearCmd(4, [4]float32{0, 0, 1, 1})))
	mustSubmit(t, dec, flat(
		shaderCmd(2, proto.StageVertex, drawVS), bindStageCmd(2, proto.StageVertex),
		shaderCmd(3, proto.StageFragment, drawFS), bindStageCmd(3, proto.StageFragment)))
	mustSubmit(t, dec, flat(
		blendCmd(4, 0, blendTarget(true, 3, 0x13, 15)), bindObjCmd(proto.ObjectBlend, 4),
		rasterizerCmd(5, 1<<14), bindObjCmd(proto.ObjectRasterizer, 5),
		dsaCmd(6, 0, 0), bindObjCmd(proto.ObjectDSA, 6),
		vertexElementsCmd(7,
			[4]uint32{0, 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float}),
		bindObjCmd(proto.ObjectVertexElements, 7)))
	mustSubmit(t, dec, flat(
		viewportCmd(4, -2, 0.5, 4, 6, 0.5),
		scissorCmd(1, 0, 7, 8),
		setVertexBuffersCmd([3]uint32{24, 0, 2}),
		setIndexBufferCmd(3, 2, 0),
		setConstantCmd(0, 0, floatWords(-0.5, 0, 0, 0)...)))
}

// readScene returns the 8 x 8 target of the scene with rows of 32 bytes.
func readScene(t *testing.T, dec *Decoder) []byte {
	t.Helper()
	px, err := dec.Get(vtest.Transfer{Handle: 1, Stride: 32, W: 8, H: 8, D: 1, Size: 256})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return px
}

// TestDrawScenes draws an indexed quad twice on WARP and on the hardware. A buffer update between
// the draws changes the second color, and each draw blends over the result of the first.
func TestDrawScenes(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		dec := NewDecoder(d)
		t.Cleanup(dec.Close)
		setupScene(t, dec, sceneVertices([4]float32{1, 0, 0, 0.5}))
		mustSubmit(t, dec, indexedDraw(6, -1))
		wantImage(t, "first draw", readScene(t, dec), 8, sceneExpect(sceneFirst), 2)
		putBytes(t, dec, bufBox(2, 0, 96), sceneVertices([4]float32{0, 1, 0, 0.5}))
		mustSubmit(t, dec, indexedDraw(6, -1))
		wantImage(t, "second draw", readScene(t, dec), 8, sceneExpect(sceneSecond), 2)
	})
}

// TestDrawStream replays the limited triangle recording on each device. Each TRANSFER_GET reply
// may differ by 2 in each channel from the recording.
func TestDrawStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, replies := splitRecording(t, limitedTriangle)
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
		verifyDrawReplies(t, out.Bytes(), replies, d.AdapterName())
	})
}

// TestDrawScene replays the limited scene recording on each device. The scene holds two quads in one
// index buffer, uniform changes, a scissor, a blend, and a buffer update. Each TRANSFER_GET reply may
// differ by 2 in each channel from the recording.
func TestDrawScene(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, replies := splitRecording(t, limitedScene)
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
		verifyDrawReplies(t, out.Bytes(), replies, d.AdapterName())
	})
}

// verifyDrawReplies splits got into the replies of the recording. Pixel replies may differ by 2 in
// each channel. Every other reply must equal the recording, except the renderer field.
func verifyDrawReplies(t *testing.T, got []byte, want [][]byte, adapter string) {
	t.Helper()
	renderer := rendererName(adapter)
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
		case transferReply:
			for j := range rec {
				if d := int(reply[j]) - int(rec[j]); d < -2 || d > 2 {
					t.Errorf("reply %d byte %d: got %d, want %d with a tolerance of 2", i, j, reply[j], rec[j])
				}
			}
		default:
			t.Fatalf("reply %d: %d bytes, no reply of that size", i, len(rec))
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
}

// TestDrawInputWithoutElement verifies that the decoder refuses a vertex shader that reads an input
// without an element, with the reason and before Direct3D. Direct3D refuses the input layout of that
// pair with E_INVALIDARG. The decoder continues: the elements of the scene then draw.
func TestDrawInputWithoutElement(t *testing.T) {
	dec := NewDecoder(newWARP(t))
	t.Cleanup(dec.Close)
	setupScene(t, dec, sceneVertices([4]float32{1, 0, 0, 0.5}))
	// The vertex shader reads IN[1], and this element list has only IN[0].
	mustSubmit(t, dec, flat(
		vertexElementsCmd(8, [4]uint32{0, 0, 0, proto.FormatR32G32Float}),
		bindObjCmd(proto.ObjectVertexElements, 8)))
	wantCommandErr(t, dec.Submit(indexedDraw(6, -1)), 0, "DRAW_VBO",
		"the vertex shader reads IN[1], and the vertex elements object has 1 element")
	mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectVertexElements, 7), indexedDraw(6, -1)))
	wantImage(t, "draw after the refusal", readScene(t, dec), 8, sceneExpect(sceneFirst), 2)
}

// quadPair returns eight vertices. Vertices 0 to 3 form a blue quad on the left half, and vertices 4
// to 7 form a red quad on the right half.
func quadPair() []byte {
	blue := [4]float32{0, 0, 1, 1}
	red := [4]float32{1, 0, 0, 1}
	var words []uint32
	for _, p := range [4][2]float32{{-1, -1}, {0, -1}, {0, 1}, {-1, 1}} {
		words = append(words, floatWords(p[0], p[1], blue[0], blue[1], blue[2], blue[3])...)
	}
	for _, p := range [4][2]float32{{0, -1}, {1, -1}, {1, 1}, {0, 1}} {
		words = append(words, floatWords(p[0], p[1], red[0], red[1], red[2], red[3])...)
	}
	return wordsToBytes(words)
}

// pairIndices returns twelve indexes. The first six form the blue quad, and the last six form the red quad.
func pairIndices() []byte {
	var b []byte
	for _, i := range []uint16{0, 1, 2, 0, 2, 3, 4, 5, 6, 4, 6, 7} {
		b = binary.LittleEndian.AppendUint16(b, i)
	}
	return b
}

// TestDrawIndexedSecondQuad draws the second quad of an index buffer with the Mesa encoding: start 6,
// count 6, and an index buffer offset of 12 bytes. The first quad must stay clear.
func TestDrawIndexedSecondQuad(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		dec := NewDecoder(d)
		t.Cleanup(dec.Close)
		mustCreateResource(t, dec, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 8))
		mustCreateResource(t, dec, bufArgs(2, 192))
		mustCreateResource(t, dec, bufArgs(3, 24))
		putBytes(t, dec, bufBox(2, 0, 192), quadPair())
		putBytes(t, dec, bufBox(3, 0, 24), pairIndices())
		mustSubmit(t, dec, flat(
			surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm),
			framebufferCmd(0, 1),
			clearCmd(4, [4]float32{0, 0, 0, 1}),
			shaderCmd(2, proto.StageVertex, drawVS), bindStageCmd(2, proto.StageVertex),
			shaderCmd(3, proto.StageFragment, drawFS), bindStageCmd(3, proto.StageFragment),
			blendCmd(4, 0, blendTarget(false, 0, 0, 15)), bindObjCmd(proto.ObjectBlend, 4),
			rasterizerCmd(5, 0), bindObjCmd(proto.ObjectRasterizer, 5),
			dsaCmd(6, 0, 0), bindObjCmd(proto.ObjectDSA, 6),
			vertexElementsCmd(7,
				[4]uint32{0, 0, 0, proto.FormatR32G32Float},
				[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float}),
			bindObjCmd(proto.ObjectVertexElements, 7),
			viewportCmd(4, 4, 0.5, 4, 4, 0.5),
			setVertexBuffersCmd([3]uint32{24, 0, 2})))
		mustSubmit(t, dec, flat(setIndexBufferCmd(3, 2, 12), drawCmd(6, 6, 4, 1, 1, 0, 0, 0, 0, 0, 0, 0)))
		wantImage(t, "second quad", readScene(t, dec), 8, func(x, y int) [4]byte {
			if x >= 4 {
				return [4]byte{255, 0, 0, 255}
			}
			return [4]byte{0, 0, 0, 255}
		}, 2)
	})
}

// TestDrawFirstRecordings replays the clear and triangle recordings on each device. Capability replies
// are not compared. Every other reply must match the recording with a tolerance of 2 in each byte.
func TestDrawFirstRecordings(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		for _, path := range []string{"testdata/clear.stream", "testdata/triangle.stream"} {
			client, replies := splitRecording(t, path)
			dec := NewDecoder(d)
			var out bytes.Buffer
			rw := struct {
				io.Reader
				io.Writer
			}{bytes.NewReader(client), &out}
			err := vtest.Serve(rw, dec)
			dec.Close()
			if err != nil {
				t.Fatalf("%s: Serve: %v", path, err)
			}
			verifyFirstReplies(t, path, out.Bytes(), replies)
		}
	})
}

// verifyFirstReplies splits got into the replies of the recording. The capability replies are skipped.
// Each other reply must match the recording with a tolerance of 2 in each byte.
func verifyFirstReplies(t *testing.T, path string, got []byte, want [][]byte) {
	t.Helper()
	for i, rec := range want {
		if len(got) < len(rec) {
			t.Fatalf("%s: reply %d: %d bytes left, want %d", path, i, len(got), len(rec))
		}
		reply := got[:len(rec)]
		got = got[len(rec):]
		if len(rec) == capsV1Reply || len(rec) == capsV2Reply {
			continue
		}
		for j := range rec {
			if d := int(reply[j]) - int(rec[j]); d < -2 || d > 2 {
				t.Errorf("%s: reply %d byte %d: got %d, want %d with a tolerance of 2", path, i, j, reply[j], rec[j])
				break
			}
		}
	}
	if len(got) != 0 {
		t.Fatalf("%s: %d bytes after the last recorded reply", path, len(got))
	}
}
