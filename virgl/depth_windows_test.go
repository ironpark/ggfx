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
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Paths of the recordings of the depth and stencil scenes. Each scene except stencilref2 and offset2
// draws into a framebuffer object and into the pbuffer, so it holds two pixel reads.
const (
	limitedStencil     = "testdata/limited/stencil.stream"
	limitedDepth       = "testdata/limited/depth.stream"
	limitedDSClear     = "testdata/limited/dsclear.stream"
	limitedStencilRef  = "testdata/limited/stencilref.stream"
	limitedStencilRef2 = "testdata/limited/stencilref2.stream"
	limitedDepthTex    = "testdata/limited/depthtex.stream"
	limitedOffset2     = "testdata/limited/offset2.stream"
)

// TestDepthStencilStreams replays each depth and stencil scene on each device. Each pixel of both reads
// must equal the pixel of virgl_test_server.
func TestDepthStencilStreams(t *testing.T) {
	scenes := []struct{ name, path string }{
		{"stencil", limitedStencil},
		{"depth", limitedDepth},
		{"dsclear", limitedDSClear},
		{"dsafields", limitedDSAFields},
		{"stencilref", limitedStencilRef},
		{"depthtex", limitedDepthTex},
		{"offset", limitedOffset},
	}
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		for _, s := range scenes {
			t.Run(s.name, func(t *testing.T) {
				replayScene(t, d, s.path, 2, exactTolerance)
			})
		}
	})
}

// TestStencilRef2Refused replays the scene with two stencil references. Direct3D 11 has one reference,
// so the first draw of the scene is refused with the reason. The same stream with the reference word
// 0x101 in place of 0x201 runs to its end.
func TestStencilRef2Refused(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, _ := splitRecording(t, limitedStencilRef2)
		const want = "DRAW_VBO: the two stencil faces have the references 1 and 2"
		if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Serve: error %v, want the text %q", err, want)
		}
		two := wordsToBytes(stencilRefCmd(0x201))
		if n := bytes.Count(client, two); n != 1 {
			t.Fatalf("the recording holds %d SET_STENCIL_REF commands of 0x201, want 1", n)
		}
		equal := bytes.Replace(client, two, wordsToBytes(stencilRefCmd(0x101)), 1)
		if err := serveClient(d, equal); err != nil {
			t.Fatalf("Serve with equal references: %v", err)
		}
	})
}

// TestOffset2Refused replays the decal scene. Its second draw has the polygon offset and the depth test,
// so the draw is refused with the reason. The same stream with the offset bit off in RASTERIZER 0x9 runs
// to its end.
func TestOffset2Refused(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, _ := splitRecording(t, limitedOffset2)
		const want = "DRAW_VBO: polygon offset with the depth test is not supported"
		if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Serve: error %v, want the text %q", err, want)
		}
		on := wordsToBytes([]uint32{0x9, 0x201000c2})
		if n := bytes.Count(client, on); n != 1 {
			t.Fatalf("the recording holds %d RASTERIZER 0x9 objects with S0 0x201000c2, want 1", n)
		}
		off := bytes.Replace(client, on, wordsToBytes([]uint32{0x9, 0x201000c2 &^ (1 << rsOffsetTriBit)}), 1)
		if err := serveClient(d, off); err != nil {
			t.Fatalf("Serve without the offset: %v", err)
		}
	})
}

// serveClient serves the client messages on a new decoder of d and drops the replies.
func serveClient(d *directx.Device3D, client []byte) error {
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), io.Discard}
	return vtest.Serve(rw, NewDecoder(d))
}
