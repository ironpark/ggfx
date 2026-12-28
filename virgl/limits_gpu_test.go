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
	"io"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// TestSharedTransferLimit checks that a texture read and a vtest transfer share the limit of 64 MiB. A
// read of one row with the limit as its stride is accepted, and one byte more is refused. A TRANSFER_GET
// of the limit reaches the backend, and one byte more is refused before the backend.
func TestSharedTransferLimit(t *testing.T) {
	const limit = 64 << 20
	d := newGPUDevice(t)
	tex, err := d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tex.Close)
	if _, err := tex.Read(image.Rect(0, 0, 1, 1), limit); err != nil {
		t.Fatalf("read with the limit as its stride: %v", err)
	}
	if _, err := tex.Read(image.Rect(0, 0, 1, 1), limit+1); err == nil {
		t.Fatal("read with one byte above the limit: no error")
	}

	for _, size := range []uint32{limit, limit + 1} {
		dec := newDecoder(d)
		t.Cleanup(dec.Close)
		var out bytes.Buffer
		rw := struct {
			io.Reader
			io.Writer
		}{bytes.NewReader(transferGetRequest(size)), &out}
		err := vtest.Serve(rw, dec)
		if size == limit && (err == nil || strings.Contains(err.Error(), "above 64 MiB")) {
			t.Fatalf("TRANSFER_GET of the limit: error %v, want the backend to refuse it", err)
		}
		if size == limit+1 && (err == nil || !strings.Contains(err.Error(), "above 64 MiB")) {
			t.Fatalf("TRANSFER_GET of one byte above the limit: error %v, want the size refusal", err)
		}
	}
}

// transferGetRequest returns one TRANSFER_GET message for a transfer of size bytes of the handle 1. The
// header holds the length of 11 words and ID 4. The body holds handle, level, stride, layer stride, x, y,
// z, w, h, d, and size.
func transferGetRequest(size uint32) []byte {
	var b []byte
	for _, w := range []uint32{11, 4, 1, 0, 0, 0, 0, 0, 0, 1, 1, 1, size} {
		b = binary.LittleEndian.AppendUint32(b, w)
	}
	return b
}
