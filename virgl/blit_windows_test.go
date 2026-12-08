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
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
)

// exactPixels requires each pixel of a read to equal the pixel of the recording.
func exactPixels(t *testing.T, what string, _ int, got, want []byte) {
	t.Helper()
	verifyScenePixels(t, what, got, want, exactTolerance)
}

// verifyXPixels compares a read of a texture of an X format with the recording. The R, G, and B bytes
// must be equal, and each X byte must be 255. The decoder reads the X byte as 255. The server returns
// the stored byte, so the X byte of the recording is not compared.
func verifyXPixels(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d bytes, want %d", what, len(got), len(want))
	}
	bad := 0
	for i := 0; i < len(want); i += 4 {
		x, y := i/4%textureSceneSide, i/4/textureSceneSide
		g, w := [4]byte(got[i:i+4]), [4]byte(want[i:i+4])
		if [3]byte(g[:3]) == [3]byte(w[:3]) && g[3] == 255 {
			continue
		}
		bad++
		if bad <= 8 {
			t.Errorf("%s: pixel (%d, %d) = %v, want the RGB bytes of %v and the X byte 255", what, x, y, g, w)
		}
	}
	if bad > 8 {
		t.Errorf("%s: %d pixels differ in all", what, bad)
	}
}

// TestBlitStreams replays each copy scene on each device. The scenes copy between two textures, into a
// new texture, into an RGB texture, and from the pbuffer. Each pixel of the target must equal the pixel
// of virgl_test_server. The second read of copyrgb is the RGB texture, which verifyXPixels compares.
func TestBlitStreams(t *testing.T) {
	scenes := []struct {
		name   string
		path   string
		reads  int
		verify readVerifier
	}{
		{"copysub", blitCopySub, 1, exactPixels},
		{"copyimg", blitCopyImg, 1, exactPixels},
		{"copyrgb", blitCopyRGB, 2, func(t *testing.T, what string, n int, got, want []byte) {
			t.Helper()
			if n == 1 {
				verifyXPixels(t, what, got, want)
				return
			}
			exactPixels(t, what, n, got, want)
		}},
		{"copypb", blitCopyPB, 1, exactPixels},
	}
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		for _, s := range scenes {
			t.Run(s.name, func(t *testing.T) {
				replaySceneWith(t, d, s.path, s.reads, s.verify)
			})
		}
	})
}

// TestMipmapRefused replays the mipmap scene. Its texture has the last level 6, and the decoder keeps one
// level, so RESOURCE_CREATE of that texture is refused with the reason.
func TestMipmapRefused(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *directx.Device3D) {
		client, _ := splitRecording(t, blitMipmap)
		const want = "resource 4: last level 6, want 0"
		if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Serve: error %v, want the text %q", err, want)
		}
	})
}
