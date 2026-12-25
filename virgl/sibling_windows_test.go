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
	"io"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// submitSceneState submits the state of the scene to dec. The state holds the surface, a clear to
// (0, 0, 1, 1), the shaders, the fixed state, the viewport, the scissor, and the buffers.
// The resources of the scene must be attached to dec.
func submitSceneState(t *testing.T, dec *Decoder) {
	t.Helper()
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

// TestSiblingDrawsScene draws the indexed quads of the scene with the resources of the root and the
// state of a sibling. After the sibling closes, the target keeps its pixels, and a new sibling clears it.
func TestSiblingDrawsScene(t *testing.T) {
	root := newDecoder(newWARP(t))
	t.Cleanup(root.Close)
	drawer := mustSibling(t, root)

	mustCreateResource(t, root, texArgs(1, proto.FormatB8G8R8A8Unorm, 8, 8))
	mustCreateResource(t, root, bufArgs(2, 96))
	mustCreateResource(t, root, bufArgs(3, 12))
	putBytes(t, root, bufBox(2, 0, 96), sceneVertices([4]float32{1, 0, 0, 0.5}))
	putBytes(t, root, bufBox(3, 0, 12), sceneIndices())
	mustAttach(t, drawer, 1, 2, 3)
	submitSceneState(t, drawer)

	mustSubmit(t, drawer, indexedDraw(6, -1))
	wantImage(t, "first draw", readScene(t, root), 8, sceneExpect(sceneFirst), 2)
	putBytes(t, drawer, bufBox(2, 0, 96), sceneVertices([4]float32{0, 1, 0, 0.5}))
	mustSubmit(t, drawer, indexedDraw(6, -1))
	wantImage(t, "second draw", readScene(t, root), 8, sceneExpect(sceneSecond), 2)

	drawer.Close()
	wantImage(t, "after the close", readScene(t, root), 8, sceneExpect(sceneSecond), 2)

	clearer := mustSibling(t, root)
	mustAttach(t, clearer, 1)
	mustSubmit(t, clearer, flat(
		surfaceCmd(1, 1, proto.FormatB8G8R8A8Unorm),
		framebufferCmd(0, 1),
		clearCmd(4, [4]float32{0, 1, 0, 1})))
	wantImage(t, "cleared by a new sibling", readScene(t, root), 8, func(int, int) [4]byte {
		return [4]byte{0, 255, 0, 255}
	}, 2)
}

// splitBackend is a vtest.Backend that sends the requests of one connection to three decoders of one
// family. The root creates and removes the resources. One sibling moves the bytes of the transfers,
// and another sibling runs the commands. Both siblings attach each resource that the root creates.
type splitBackend struct{ root, transfer, submit *Decoder }

var _ vtest.Backend = splitBackend{}

func (b splitBackend) Caps() (v1, v2 []byte) { return b.root.Caps() }

// CreateResource creates the resource in the root and attaches it to both siblings.
func (b splitBackend) CreateResource(r vtest.ResourceArgs) error {
	if err := b.root.CreateResource(r); err != nil {
		return err
	}
	if err := b.transfer.Attach(r.Handle); err != nil {
		return err
	}
	return b.submit.Attach(r.Handle)
}

func (b splitBackend) UnrefResource(handle uint32) error       { return b.root.UnrefResource(handle) }
func (b splitBackend) Put(x vtest.Transfer, data []byte) error { return b.transfer.Put(x, data) }
func (b splitBackend) Get(x vtest.Transfer) ([]byte, error)    { return b.transfer.Get(x) }
func (b splitBackend) Submit(words []uint32) error             { return b.submit.Submit(words) }

// Close closes the root first, so the siblings outlive it.
func (b splitBackend) Close() {
	b.root.Close()
	b.transfer.Close()
	b.submit.Close()
}

// replayRecording sends the client messages of a recording to b and returns the replies of Serve.
func replayRecording(t *testing.T, path string, b vtest.Backend) []byte {
	t.Helper()
	client, _ := splitRecording(t, path)
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, b); err != nil {
		t.Fatalf("%s: Serve: %v", path, err)
	}
	return out.Bytes()
}

// TestSiblingRecordings replays each recording through one decoder and through three siblings of one
// family. The replies must be the same bytes, and they must pass the verifier of the recording.
func TestSiblingRecordings(t *testing.T) {
	d := newWARP(t)
	verifiers := map[string]func(t *testing.T, path string, got []byte, want [][]byte){
		"testdata/clear.stream":    verifyFirstReplies,
		"testdata/triangle.stream": verifyFirstReplies,
		"testdata/limited/clear.stream": func(t *testing.T, _ string, got []byte, want [][]byte) {
			verifyReplies(t, got, want, d.AdapterName())
		},
		"testdata/limited/triangle.stream": func(t *testing.T, _ string, got []byte, want [][]byte) {
			verifyDrawReplies(t, got, want, d.AdapterName())
		},
		"testdata/limited/scene.stream": func(t *testing.T, _ string, got []byte, want [][]byte) {
			verifyDrawReplies(t, got, want, d.AdapterName())
		},
		"testdata/limited/texture.stream": func(t *testing.T, _ string, got []byte, want [][]byte) {
			verifyTextureReplies(t, got, want, d.AdapterName())
		},
	}
	if len(verifiers) != len(decoderRecordings) {
		t.Fatalf("%d verifiers for %d recordings", len(verifiers), len(decoderRecordings))
	}
	for _, path := range decoderRecordings {
		verify, ok := verifiers[path]
		if !ok {
			t.Fatalf("no verifier for %s", path)
		}
		t.Run(path, func(t *testing.T) {
			single := replayRecording(t, path, newDecoder(d))

			root := newDecoder(d)
			transfer, err := root.NewSibling()
			if err != nil {
				t.Fatal(err)
			}
			submit, err := transfer.NewSibling()
			if err != nil {
				t.Fatal(err)
			}
			split := replayRecording(t, path, splitBackend{root, transfer, submit})

			if !bytes.Equal(split, single) {
				t.Fatalf("replies through three siblings differ from one decoder: %d and %d bytes", len(split), len(single))
			}
			_, replies := splitRecording(t, path)
			verify(t, path, split, replies)
		})
	}
}

// TestNewDeviceDecoder verifies the constructor on WARP. The decoder owns the device, so the device stays
// open until the last decoder of the family closes.
func TestNewDeviceDecoder(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	warp := newWARP(t)

	root, name, err := NewDeviceDecoder(DeviceOptions{WARP: true})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	t.Cleanup(root.Close)
	if name == "" || name != warp.AdapterName() {
		t.Fatalf("adapter name %q, want %q", name, warp.AdapterName())
	}
	v1, v2 := root.Caps()
	want1, want2 := Caps(name)
	if !bytes.Equal(v1, want1) || !bytes.Equal(v2, want2) {
		t.Fatal("the capability sets do not come from the adapter name")
	}

	dev, ok := root.dev.(*d3d11.Device3D)
	if !ok {
		t.Fatalf("the device is %T, want *d3d11.Device3D", root.dev)
	}
	sib := mustSibling(t, root)
	desc := gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	root.Close()
	tex, err := dev.NewTexture(desc)
	if err != nil {
		t.Fatalf("the device after the root closed: %v", err)
	}
	tex.Close()

	sib.Close()
	if tex, err := dev.NewTexture(desc); err == nil {
		tex.Close()
		t.Fatal("the device is open after the last decoder closed")
	}
}

// TestNewDeviceDecoderHardware verifies that the default options select an adapter other than WARP. On a
// computer without a GPU, Windows gives the software adapter for these options too. The word warp in the list
// GGFX_DIRECTX marks such a computer, as in the tests of ggfx.
func TestNewDeviceDecoderHardware(t *testing.T) {
	for word := range strings.SplitSeq(os.Getenv("GGFX_DIRECTX"), ",") {
		if strings.TrimSpace(word) == "warp" {
			t.Skip("GGFX_DIRECTX has the word warp: this computer has no GPU")
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, name, err := NewDeviceDecoder(DeviceOptions{})
	if err != nil {
		t.Skipf("no hardware device: %v", err)
	}
	t.Cleanup(dec.Close)
	if warp := newWARP(t); name == warp.AdapterName() {
		t.Fatalf("the default options selected the WARP adapter %q", name)
	}
}

// TestNewDeviceDecoderMaxDecoders verifies the option of the family. The default is 64 decoders, a
// value above 0 sets the limit, and a negative value gives an error.
func TestNewDeviceDecoderMaxDecoders(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, _, err := NewDeviceDecoder(DeviceOptions{WARP: true, MaxDecoders: 2})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	t.Cleanup(dec.Close)
	mustSibling(t, dec)
	_, err = dec.NewSibling()
	wantErr(t, err, "the limit is 2")

	if _, _, err := NewDeviceDecoder(DeviceOptions{WARP: true, MaxDecoders: -1}); err == nil {
		t.Fatal("a negative MaxDecoders gave no error")
	}

	def, _, err := NewDeviceDecoder(DeviceOptions{WARP: true})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	t.Cleanup(def.Close)
	for range 63 {
		mustSibling(t, def)
	}
	_, err = def.NewSibling()
	wantErr(t, err, "the limit is 64")
}
