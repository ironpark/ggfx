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

package directx_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// sceneRecording is a Mesa recording of the decoder. It draws two quads with uniform changes, a scissor,
// and a blend, so it makes more than one pipeline.
const sceneRecording = "../../../virgl/testdata/limited/scene.stream"

// Sizes of the replies of GET_CAPS and GET_CAPS2: an 8-byte header and the capset. The capsets hold the
// name of the adapter, so the test does not compare them with the recording.
const (
	capsV1Reply = 316
	capsV2Reply = 1392
)

// sceneTolerance is the largest difference of a reply byte from the recording. TestDrawScene of the
// decoder allows the same difference.
const sceneTolerance = 2

// splitScene returns the client bytes and the server replies of the scene recording.
func splitScene(t *testing.T) ([]byte, [][]byte) {
	t.Helper()
	msgs, err := proto.ReadStream(sceneRecording)
	if err != nil {
		t.Fatal(err)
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

// replayScene serves the client bytes with a new decoder on d and returns the replies. vtest.Serve
// closes the decoder at the end, and the decoder closes its pipelines.
func replayScene(t *testing.T, d *directx.Device3D, client []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, virgl.NewDecoder(d)); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return out.Bytes()
}

// verifySceneReplies compares the replies with the recording. A capset reply is not compared, and each
// byte of another reply may differ by sceneTolerance.
func verifySceneReplies(t *testing.T, got []byte, want [][]byte) {
	t.Helper()
	for i, rec := range want {
		if len(got) < len(rec) {
			t.Fatalf("reply %d: %d bytes left, want %d", i, len(got), len(rec))
		}
		reply := got[:len(rec)]
		got = got[len(rec):]
		if len(rec) == capsV1Reply || len(rec) == capsV2Reply {
			continue
		}
		for j := range rec {
			if d := int(reply[j]) - int(rec[j]); d < -sceneTolerance || d > sceneTolerance {
				t.Fatalf("reply %d byte %d: got %d, want %d with a tolerance of %d", i, j, reply[j], rec[j], sceneTolerance)
			}
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
}

// TestDecoderReusesBytecodeAfterClose replays the scene twice on one device, each time with a new
// decoder. The first decoder closes its pipelines at its end. The second decoder makes its pipelines
// without a compile, and it gives the replies of the first decoder.
func TestDecoderReusesBytecodeAfterClose(t *testing.T) {
	for _, c := range []struct {
		name string
		warp bool
	}{{"warp", true}, {"hardware", false}} {
		t.Run(c.name, func(t *testing.T) {
			d, err := directx.NewDevice3D(directx.Device3DOptions{WARP: c.warp})
			if err != nil {
				t.Skipf("device with WARP %v is not available: %v", c.warp, err)
			}
			t.Cleanup(d.Close)
			compiles := directx.CompileCount(d)
			client, replies := splitScene(t)

			first := replayScene(t, d, client)
			verifySceneReplies(t, first, replies)
			n := compiles()
			if n == 0 {
				t.Fatal("the first replay compiled no stage")
			}

			second := replayScene(t, d, client)
			if got := compiles(); got != n {
				t.Errorf("the second replay compiled %d stages, want 0", got-n)
			}
			if !bytes.Equal(second, first) {
				t.Error("the replies of the second replay differ from the replies of the first replay")
			}
		})
	}
}
