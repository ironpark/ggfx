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
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// paddedText returns text with empty lines before its last line, so that the text and its zero byte have
// maxShaderText bytes.
func paddedText(text string) string {
	head, _, _ := strings.Cut(text, "  1: END")
	return head + strings.Repeat("\n", maxShaderText-1-len(text)) + text[len(head):]
}

// shaderPartsCmd returns CREATE_OBJECT of a SHADER in parts of 128 KiB, because one command holds less than
// 256 KiB.
func shaderPartsCmd(handle, stage uint32, text string) []uint32 {
	b := append([]byte(text), 0)
	const part = 128 << 10
	var words []uint32
	for off := 0; off < len(b); off += part {
		offset := uint32(len(b))
		if off > 0 {
			offset = uint32(off) | shaderContinue
		}
		words = append(words, cmdWords(proto.CmdCreateObject, proto.ObjectShader,
			shaderWords(handle, stage, offset, packBytes(b[off:min(off+part, len(b))]))...)...)
	}
	return words
}

// heapBytes returns the bytes of the live objects of the heap after a collection.
func heapBytes() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// wantSmallGrowth fails the test when the heap holds 4 MiB more than start. Each caller makes 32 MiB of text.
func wantSmallGrowth(t *testing.T, start int64, what string) {
	t.Helper()
	growth := heapBytes() - start
	t.Logf("%s: the heap grew by %d KiB", what, growth>>10)
	if growth > 4<<20 {
		t.Fatalf("%s: the heap grew by %d KiB, want at most 4096", what, growth>>10)
	}
}

// TestShaderReleasesText completes 32 shaders of 1 MiB. The text of a complete shader does not count
// against the limits of the shader text, so the parsed shader must not keep it.
func TestShaderReleasesText(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	text := paddedText(drawVS)
	start := heapBytes()
	for h := range uint32(32) {
		mustSubmit(t, dec, shaderPartsCmd(h+1, proto.StageVertex, text))
	}
	if n := dec.ctx.counts.text; n != 0 {
		t.Fatalf("%d bytes of text count after the last part, want 0", n)
	}
	wantSmallGrowth(t, start, "32 complete shaders")
	runtime.KeepAlive(dec)
}

// TestPipelineReleasesShader draws with shaders and destroys them. The cached pipelines stay, and they keep
// neither the text nor the parsed shader.
func TestPipelineReleasesShader(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	text := paddedText(drawVS)
	start := heapBytes()
	var refs []weak.Pointer[tgsi.Shader]
	for i := range uint32(32) {
		h := 100 + i
		mustSubmit(t, dec, flat(shaderPartsCmd(h, proto.StageVertex, text), bindStageCmd(h, proto.StageVertex), plainDraw(3)))
		refs = append(refs, weak.Make(shaderAt(t, dec.ctx, h).shader))
		mustSubmit(t, dec, cmdWords(proto.CmdDestroyObject, proto.ObjectShader, h))
	}
	wantCounts(t, dev, 32, 32)
	wantSmallGrowth(t, start, "32 destroyed shaders")
	alive := 0
	for _, r := range refs {
		if r.Value() != nil {
			alive++
		}
	}
	if alive != 0 {
		t.Errorf("%d of %d destroyed shaders are alive, want 0", alive, len(refs))
	}
	runtime.KeepAlive(dec)
}

// TestCloseReleasesState keeps a closed decoder. It must not keep its objects, its family, or its device.
func TestCloseReleasesState(t *testing.T) {
	root, _ := newFakeDecoder(t)
	sib := mustSibling(t, root)
	for _, c := range []struct {
		name string
		d    *Decoder
	}{{"a sibling that closes first", sib}, {"the last decoder", root}} {
		mustSubmit(t, c.d, setConstantCmd(proto.StageVertex, 0, make([]uint32, 64)...))
		c.d.Close()
		if c.d.dev != nil || c.d.res != nil || c.d.fam != nil || c.d.ctx != nil || c.d.pipelines != nil {
			t.Errorf("%s: the closed decoder keeps its state", c.name)
		}
		if v1, v2 := c.d.Caps(); len(v1) == 0 || len(v2) == 0 {
			t.Errorf("%s: no capability sets after Close", c.name)
		}
		c.d.Close()
	}
}
