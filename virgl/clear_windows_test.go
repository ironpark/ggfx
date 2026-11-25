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
	"io"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/gpu3d"
	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Sizes of the server replies of the limited recording, in bytes, header included.
const (
	capsV1Reply   = 316  // GET_CAPS: 8-byte header and 308 bytes of set 1
	capsV2Reply   = 1392 // GET_CAPS2: 8-byte header and 1384 bytes of set 2
	transferReply = 4    // TRANSFER_GET of one pixel
	busyReply     = 12   // RESOURCE_BUSY_WAIT: 8-byte header and one word
)

// Position of the renderer field in a GET_CAPS2 reply: the 8-byte header, then offset 696 of the body.
const (
	replyHeader    = 8
	rendererOffset = replyHeader + 696
)

// TestClearStream replays the limited clear recording through vtest.Serve on each device.
// The replies must equal the recorded replies, except the renderer field and the pixel tolerance.
func TestClearStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, replies := splitRecording(t, limitedClear)
		var out bytes.Buffer
		rw := struct {
			io.Reader
			io.Writer
		}{bytes.NewReader(client), &out}
		if err := vtest.Serve(rw, NewDecoder(d)); err != nil {
			t.Fatalf("Serve: %v", err)
		}
		verifyReplies(t, out.Bytes(), replies, d.AdapterName())
	})
}

// verifyReplies splits got into the replies of the recording, and compares each one with its record.
func verifyReplies(t *testing.T, got []byte, want [][]byte, adapter string) {
	t.Helper()
	renderer := rendererName(adapter)
	for i, rec := range want {
		if len(got) < len(rec) {
			t.Fatalf("reply %d: %d bytes left, want %d", i, len(got), len(rec))
		}
		reply := got[:len(rec)]
		got = got[len(rec):]
		switch len(rec) {
		case capsV1Reply:
			if !bytes.Equal(reply, rec) {
				t.Errorf("reply %d: GET_CAPS differs from the recording", i)
			}
		case capsV2Reply:
			verifyCapsV2(t, i, reply, rec, renderer)
		case transferReply:
			verifyPixel(t, i, reply, rec)
		case busyReply:
			if !bytes.Equal(reply, rec) {
				t.Errorf("reply %d: RESOURCE_BUSY_WAIT differs from the recording", i)
			}
		default:
			t.Fatalf("reply %d: %d bytes, no reply of that size", i, len(rec))
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
}

// verifyCapsV2 compares a GET_CAPS2 reply with the recording. The renderer field holds the adapter name,
// so the test verifies that field with rendererName and the other bytes with the recording.
func verifyCapsV2(t *testing.T, i int, reply, rec []byte, renderer [rendererField]byte) {
	t.Helper()
	end := rendererOffset + rendererField
	if !bytes.Equal(reply[rendererOffset:end], renderer[:]) {
		t.Errorf("reply %d: renderer field %q, want the adapter name", i, reply[rendererOffset:end])
	}
	got := slices.Concat(reply[:rendererOffset], reply[end:])
	want := slices.Concat(rec[:rendererOffset], rec[end:])
	if !bytes.Equal(got, want) {
		t.Errorf("reply %d: GET_CAPS2 differs from the recording outside the renderer field", i)
	}
}

// verifyPixel compares the four bytes of a TRANSFER_GET reply with the recording, with a tolerance of 1.
func verifyPixel(t *testing.T, i int, reply, rec []byte) {
	t.Helper()
	for j := range rec {
		if d := int(reply[j]) - int(rec[j]); d < -1 || d > 1 {
			t.Errorf("reply %d byte %d: got %d, want %d with a tolerance of 1", i, j, reply[j], rec[j])
		}
	}
}

// TestClearFormats clears each color format on WARP, and reads every pixel back.
// The color bytes follow the byte order of the format. The X formats read alpha as 255.
func TestClearFormats(t *testing.T) {
	cases := []struct {
		name   string
		format uint32
		alpha  float32
		pixel  [4]byte
	}{
		{"BGRA8", proto.FormatB8G8R8A8Unorm, 1, [4]byte{153, 102, 51, 255}},
		{"BGRX8", proto.FormatB8G8R8X8Unorm, 0, [4]byte{153, 102, 51, 255}},
		{"RGBA8", proto.FormatR8G8B8A8Unorm, 1, [4]byte{51, 102, 153, 255}},
		{"RGBX8", proto.FormatR8G8B8X8Unorm, 0, [4]byte{51, 102, 153, 255}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec := NewDecoder(newWARP(t))
			t.Cleanup(dec.Close)
			mustCreateResource(t, dec, texArgs(1, c.format, 4, 4))
			color := [4]float32{0.2, 0.4, 0.6, c.alpha}
			mustSubmit(t, dec, flat(surfaceCmd(1, 1, c.format), framebufferCmd(0, 1), clearCmd(4, color)))
			got, err := dec.Get(vtest.Transfer{Handle: 1, Stride: 16, W: 4, H: 4, D: 1, Size: 64})
			if err != nil {
				t.Fatal(err)
			}
			for p := range 16 {
				if !bytes.Equal(got[4*p:4*p+4], c.pixel[:]) {
					t.Fatalf("pixel %d is % x, want % x", p, got[4*p:4*p+4], c.pixel[:])
				}
			}
		})
	}
}

// liveCount counts the textures of a counting device. Live is the number that is not closed.
type liveCount struct{ created, live int }

// countingDevice wraps a device and counts the textures that it creates.
type countingDevice struct {
	gpu3d.Device
	count *liveCount
}

// NewTexture creates a texture that the count tracks until the texture is closed.
func (d *countingDevice) NewTexture(desc gpu3d.TextureDesc) (gpu3d.Texture, error) {
	tex, err := d.Device.NewTexture(desc)
	if err != nil {
		return nil, err
	}
	d.count.created++
	d.count.live++
	return &countedTexture{Texture: tex, count: d.count}, nil
}

// countedTexture is a texture that lowers the live count once when it closes.
type countedTexture struct {
	gpu3d.Texture
	count  *liveCount
	closed bool
}

// Close releases the texture. A second call does nothing.
func (t *countedTexture) Close() {
	if t.closed {
		return
	}
	t.closed = true
	t.count.live--
	t.Texture.Close()
}

// TestDecoderReferences runs 50 connections, each on its own WARP device, and verifies that no texture stays alive.
func TestDecoderReferences(t *testing.T) {
	for i := range 50 {
		var count liveCount
		d, err := directx.NewDevice3D(directx.Device3DOptions{WARP: true})
		if err != nil {
			t.Fatalf("connection %d: WARP device: %v", i, err)
		}
		dec := NewDecoder(&countingDevice{Device: d, count: &count})
		if err := runConnection(dec); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		dec.Close()
		d.Close()
		if count.created == 0 || count.live != 0 {
			t.Fatalf("connection %d: %d textures created, %d alive after Close", i, count.created, count.live)
		}
	}
}

// runConnection creates two textures and two surfaces, clears both, removes one texture,
// and reads one pixel of the other.
func runConnection(dec *Decoder) error {
	if err := dec.CreateResource(texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64)); err != nil {
		return err
	}
	if err := dec.CreateResource(texArgs(2, proto.FormatB8G8R8A8Unorm, 32, 32)); err != nil {
		return err
	}
	if err := dec.Submit(flat(surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 1), clearCmd(4, clearColor))); err != nil {
		return err
	}
	if err := dec.Submit(flat(surfaceCmd(2, 2, proto.FormatB8G8R8A8Unorm), framebufferCmd(0, 2), clearCmd(4, clearColor))); err != nil {
		return err
	}
	if err := dec.UnrefResource(2); err != nil {
		return err
	}
	px, err := dec.Get(vtest.Transfer{Handle: 1, Stride: 256, W: 1, H: 1, D: 1, Size: 4})
	if err != nil {
		return err
	}
	if want := []byte{51, 102, 153, 255}; !bytes.Equal(px, want) {
		return fmt.Errorf("pixel % x, want % x", px, want)
	}
	return nil
}
