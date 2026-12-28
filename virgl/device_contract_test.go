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
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// This file tests what the decoder does with the answers of a device: the format of the target and the depth
// target in the key of a pipeline, the shader language of a pair, the memory estimate of a texture, and the
// bounds check of the vertices.

// TestPipelineKeyTargetFormat verifies that the format of the color target is a part of the pipeline: a
// target of another format gets a new pipeline with that format, and a second target of a known format gets
// none. A device builds the blend state of a target without alpha in NewPipeline, so RGBX8 differs from
// RGBA8. The shaders are the same, so one pair is translated.
func TestPipelineKeyTargetFormat(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustCreateResource(t, dec, texArgs(5, proto.FormatR8G8B8X8Unorm, 64, 64))
	mustCreateResource(t, dec, texArgs(6, proto.FormatB8G8R8A8Unorm, 64, 64))
	mustCreateResource(t, dec, texArgs(7, proto.FormatB8G8R8X8Unorm, 64, 64))
	mustCreateResource(t, dec, texArgs(8, proto.FormatR8G8B8A8Unorm, 64, 64))
	// The surface 1 of the fixture is the RGBA8 texture 1.
	mustSubmit(t, dec, flat(
		surfaceCmd(11, 5, proto.FormatR8G8B8X8Unorm), surfaceCmd(12, 6, proto.FormatB8G8R8A8Unorm),
		surfaceCmd(13, 7, proto.FormatB8G8R8X8Unorm), surfaceCmd(14, 8, proto.FormatR8G8B8A8Unorm)))

	steps := []struct {
		surface uint32
		want    gpu3d.Format
		pipes   int // pipelines after the draw
	}{
		{1, gpu3d.FormatRGBA8, 1},
		{11, gpu3d.FormatRGBX8, 2},
		{1, gpu3d.FormatRGBA8, 2},
		{12, gpu3d.FormatBGRA8, 3},
		{13, gpu3d.FormatBGRX8, 4},
		{14, gpu3d.FormatRGBA8, 4}, // another texture of a known format
		{11, gpu3d.FormatRGBX8, 4},
	}
	for i, s := range steps {
		mustSubmit(t, dec, flat(framebufferCmd(0, s.surface), plainDraw(3)))
		wantCounts(t, dev, s.pipes, i+1)
		var n int
		if _, err := fmt.Sscanf(pipeName(t, dev.draws[i].Pipeline), "pipeline%d", &n); err != nil {
			t.Fatal(err)
		}
		desc := dev.descs[n-1]
		if desc.TargetFormat != s.want || desc.HasDepth {
			t.Errorf("step %d: target format %d and depth %t, want %d and no depth", i, desc.TargetFormat, desc.HasDepth, s.want)
		}
	}
	for i, d := range dev.descs[1:] {
		if d.VertexSource != dev.descs[0].VertexSource || d.FragmentSource != dev.descs[0].FragmentSource {
			t.Errorf("pipeline %d has another shader text than pipeline 1", i+2)
		}
	}
	if n := len(dec.fam.pairs.pairs); n != 1 {
		t.Errorf("%d translated pairs, want 1", n)
	}

	// Two keys that differ only in the target format, or only in the depth flag, are two keys.
	a := pipelineKey{targetFormat: gpu3d.FormatRGBA8}
	b, c := a, a
	b.targetFormat = gpu3d.FormatRGBX8
	c.hasDepth = true
	if a == b || a == c || b == c {
		t.Error("the target format or the depth flag is not a part of the key")
	}
	if d := b.desc(shaderPair{}); d.TargetFormat != gpu3d.FormatRGBX8 || d.HasDepth {
		t.Errorf("descriptor %+v, want the format RGBX8 and no depth", d)
	}
	if d := c.desc(shaderPair{}); d.TargetFormat != gpu3d.FormatRGBA8 || !d.HasDepth {
		t.Errorf("descriptor %+v, want the format RGBA8 and depth", d)
	}
}

// TestPipelineKeyHasDepth verifies that a pipeline tells whether its draws have a depth target. A draw whose
// state turns on no test gets no depth target, also with a depth surface, so its pipeline has no depth. The
// same shaders with the depth test get a second pipeline. Each draw has a depth target exactly when its
// pipeline has depth.
func TestPipelineKeyHasDepth(t *testing.T) {
	dec, dev := newDepthFixture(t, 64, 64, proto.BindDepthStencil)
	// The DSA 7 of the fixture turns on no test. The DSA 20 has the depth test, the depth write, and LESS.
	mustSubmit(t, dec, dsaWordsCmd(20, 0x7, 0, 0))
	draw := func(dsa uint32) {
		t.Helper()
		mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectDSA, dsa), plainDraw(3)))
	}
	draw(7)
	wantCounts(t, dev, 1, 1)
	draw(20)
	wantCounts(t, dev, 2, 2)
	draw(7)
	draw(20)
	wantCounts(t, dev, 2, 4)
	mustSubmit(t, dec, flat(framebufferCmd(0, 1), plainDraw(3))) // no depth surface, the test is ignored
	wantCounts(t, dev, 2, 5)

	for i, call := range dev.draws {
		var n int
		if _, err := fmt.Sscanf(pipeName(t, call.Pipeline), "pipeline%d", &n); err != nil {
			t.Fatal(err)
		}
		desc := dev.descs[n-1]
		if desc.HasDepth != (call.DepthTarget != nil) {
			t.Errorf("draw %d: the pipeline has depth: %t, the draw has a depth target: %t", i, desc.HasDepth, call.DepthTarget != nil)
		}
		if desc.TargetFormat != gpu3d.FormatRGBA8 {
			t.Errorf("draw %d: target format %d, want RGBA8", i, desc.TargetFormat)
		}
	}
	if dev.descs[0].HasDepth || !dev.descs[1].HasDepth {
		t.Errorf("depth flags %t and %t, want false and true", dev.descs[0].HasDepth, dev.descs[1].HasDepth)
	}
}

// TestPairLanguage verifies that the decoder translates a pair to the language of its device.
func TestPairLanguage(t *testing.T) {
	for _, c := range []struct {
		name   string
		lang   gpu3d.ShaderLanguage
		vs, fs string // a part of the text of each stage
	}{
		{"HLSL", gpu3d.ShaderHLSL, "register(b0)", "SV_Target"},
		{"MSL", gpu3d.ShaderMSL, "constant VSConst& vc [[buffer(16)]]", "[[color(0)]]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newDrawFixture(t, "")
			dev.lang = c.lang
			mustSubmit(t, dec, plainDraw(3))
			wantCounts(t, dev, 1, 1)
			desc := dev.descs[0]
			if !strings.Contains(desc.VertexSource, c.vs) || !strings.Contains(desc.FragmentSource, c.fs) {
				t.Errorf("the texts lack %q or %q:\n%s\n%s", c.vs, c.fs, desc.VertexSource, desc.FragmentSource)
			}
			if desc.VertexEntry != "vs_main" || desc.FragmentEntry != "fs_main" {
				t.Errorf("entries %q and %q, want vs_main and fs_main", desc.VertexEntry, desc.FragmentEntry)
			}
			if err := desc.Validate(); err != nil {
				t.Errorf("descriptor: %v", err)
			}
		})
	}
	// A device with a language that the decoder does not know gets no pipeline.
	dec, dev := newDrawFixture(t, "")
	dev.lang = gpu3d.ShaderLanguage(9)
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "shader language 9 is not supported")
	wantCounts(t, dev, 0, 0)
}

// depth8 is the estimate of a device that stores a depth texel in 8 bytes, twice the 4 bytes of
// gpu3d.FormatD24S8. Each other format keeps the estimate of gpu3d.
func depth8(desc gpu3d.TextureDesc) int {
	if desc.Format.Depth() {
		return max(2*gpu3d.TiledBytes(desc.Width, desc.Height, desc.Format), gpu3d.MinResourceBytes)
	}
	return desc.MemoryBytes()
}

// TestTextureMemoryDevice verifies that a texture counts the estimate of the device against the total of the
// family, and that unref gives back the bytes that create counted.
func TestTextureMemoryDevice(t *testing.T) {
	tbl, dev := newTestTable(t)
	dev.texBytes = depth8
	mustCreate(t, tbl, depthTexArgs(1, 256, 256, proto.BindDepthStencil))
	if want := int64(256 * 256 * 8); tbl.total != want || tbl.items[1].memBytes != want {
		t.Fatalf("total %d and record %d after a depth texture, want %d", tbl.total, tbl.items[1].memBytes, want)
	}
	mustCreate(t, tbl, texArgs(2, proto.FormatR8G8B8A8Unorm, 256, 256))
	if want := int64(256*256*8 + 256*256*4); tbl.total != want {
		t.Fatalf("total %d after a color texture, want %d: a color texel has 4 bytes", tbl.total, want)
	}
	mustCreate(t, tbl, depthTexArgs(3, 1, 1, proto.BindDepthStencil)) // one tile
	mustCreate(t, tbl, depthArgs(4, 100, 100))                        // a depth record has no GPU object
	mustCreate(t, tbl, bufArgs(5, 1000))
	want := int64(256*256*8 + 256*256*4 + 128*128*8 + 100*100*4 + 1000)
	if tbl.total != want {
		t.Fatalf("total %d, want %d", tbl.total, want)
	}

	// The estimate changes. Each unref gives back the bytes of its create.
	dev.texBytes = func(gpu3d.TextureDesc) int { return 1 << 28 }
	for _, h := range []uint32{1, 3, 2, 5, 4} {
		if err := tbl.unref(h); err != nil {
			t.Fatal(err)
		}
	}
	if tbl.total != 0 || len(tbl.items) != 0 {
		t.Fatalf("total %d and %d records after each unref, want 0 and 0", tbl.total, len(tbl.items))
	}

	// An estimate below the one of gpu3d does not lower the count.
	dev.texBytes = func(gpu3d.TextureDesc) int { return 0 }
	mustCreate(t, tbl, depthTexArgs(6, 256, 256, proto.BindDepthStencil))
	if want := int64(256 * 256 * 4); tbl.total != want {
		t.Fatalf("total %d with an estimate of 0, want %d", tbl.total, want)
	}
	tbl.close()
	if tbl.total != 0 {
		t.Fatalf("total %d after close, want 0", tbl.total)
	}
}

// TestTextureMemoryFailure verifies that a texture that the device does not create counts nothing, for a color
// texture and for a depth texture, and that the next create counts as the first one.
func TestTextureMemoryFailure(t *testing.T) {
	tbl, dev := newTestTable(t)
	dev.texBytes = depth8
	mustCreate(t, tbl, depthTexArgs(1, 128, 128, proto.BindDepthStencil))
	before := tbl.total
	if before != 128*128*8 {
		t.Fatalf("total %d, want %d", before, 128*128*8)
	}
	dev.fail["new-texture"] = true
	for _, a := range []vtest.ResourceArgs{
		depthTexArgs(2, 512, 512, proto.BindDepthStencil),
		texArgs(2, proto.FormatR8G8B8A8Unorm, 512, 512),
	} {
		err := tbl.create(a)
		if err == nil || !strings.Contains(err.Error(), errFake.Error()) {
			t.Fatalf("create: error %v, want the failure of the device", err)
		}
		if tbl.total != before || len(tbl.items) != 1 {
			t.Fatalf("total %d and %d records after a failed create, want %d and 1", tbl.total, len(tbl.items), before)
		}
	}
	dev.fail["new-texture"] = false
	mustCreate(t, tbl, depthTexArgs(2, 512, 512, proto.BindDepthStencil))
	if want := before + 512*512*8; tbl.total != want {
		t.Fatalf("total %d, want %d", tbl.total, want)
	}
}

// TestTextureMemoryQuota fills the total of a family with depth textures of 4096 x 4096 texels. With 4 bytes
// for a texel, 16 of them hold 1 GiB. With the 8 bytes of the device, 8 of them do. The create past the limit
// calls no device, and it counts nothing.
func TestTextureMemoryQuota(t *testing.T) {
	for _, c := range []struct {
		name  string
		bytes func(gpu3d.TextureDesc) int
		fit   int
		tile  int64 // bytes that a depth texture of one texel counts
	}{{"gpu3d estimate", nil, 16, 128 * 128 * 4}, {"8 bytes for a depth texel", depth8, 8, 128 * 128 * 8}} {
		t.Run(c.name, func(t *testing.T) {
			tbl, dev := newTestTable(t)
			dev.texBytes = c.bytes
			for i := range c.fit {
				mustCreate(t, tbl, depthTexArgs(uint32(i+1), 4096, 4096, proto.BindDepthStencil))
			}
			if tbl.total != maxTotalBytes {
				t.Fatalf("total %d after %d textures, want %d", tbl.total, c.fit, maxTotalBytes)
			}
			calls := len(dev.calls)
			err := tbl.create(depthTexArgs(99, 1, 1, proto.BindDepthStencil))
			wantErr(t, err, fmt.Sprintf("resource 99: the total would be %d bytes, the limit is %d", maxTotalBytes+c.tile, maxTotalBytes))
			if len(dev.calls) != calls || tbl.total != maxTotalBytes || len(tbl.items) != c.fit {
				t.Fatalf("the refused create changed the table: %d calls, total %d, %d records", len(dev.calls)-calls, tbl.total, len(tbl.items))
			}
			if err := tbl.unref(1); err != nil {
				t.Fatal(err)
			}
			mustCreate(t, tbl, depthTexArgs(99, 4096, 4096, proto.BindDepthStencil))
			if tbl.total != maxTotalBytes {
				t.Fatalf("total %d after a texture took the place of another, want %d", tbl.total, maxTotalBytes)
			}
		})
	}
}

// newBoundsFixture returns the decoder and the device of newDrawFixture, for a device that needs the bounds
// check of the vertices. The vertex buffer 0 is the resource 2 of 96 bytes with the stride 24. The element 0
// has 8 bytes at the offset 0 and the element 1 has 16 bytes at the offset 8, so the buffer holds the
// vertices 0 to 3.
func newBoundsFixture(t *testing.T) (*Decoder, *drawDevice) {
	t.Helper()
	dec, dev := newDrawFixture(t, "")
	dev.boundsCheck = true
	return dec, dev
}

// wantRefusedBeforePipeline fails the test unless err is the error of the draw command with text, and the
// decoder translated no pair, created no pipeline, and gave the device no draw.
func wantRefusedBeforePipeline(t *testing.T, dec *Decoder, dev *drawDevice, err error, text string) {
	t.Helper()
	wantCommandErr(t, err, 0, "DRAW_VBO", text)
	wantCounts(t, dev, 0, 0)
	if dec.submitPipelines != 0 || dec.submitPairs != 0 || len(dec.pipelines) != 0 || len(dec.fam.pairs.pairs) != 0 {
		t.Fatalf("the refused draw reached pipelineFor: %d pipelines and %d pairs of the submit, %d cached pipelines, %d cached pairs",
			dec.submitPipelines, dec.submitPairs, len(dec.pipelines), len(dec.fam.pairs.pairs))
	}
	for _, c := range dev.calls {
		if strings.HasPrefix(c, "new-pipeline") || strings.HasPrefix(c, "draw ") {
			t.Fatalf("the refused draw gave the device the call %q", c)
		}
	}
}

// firstDraw returns a draw of count triangle vertices from the vertex first, without indexes.
func firstDraw(first, count uint32) []uint32 {
	return drawCmd(first, count, 4, 0, 1, 0, 0, 0, 0, 0, 0, 0)
}

// TestBoundsPlainDraw checks the vertices of a draw without indexes: the last vertex is first + count - 1.
func TestBoundsPlainDraw(t *testing.T) {
	cases := []struct {
		name         string
		first, count uint32
		text         string
	}{
		{"three vertices", 0, 3, ""},
		{"the last vertex of the buffer", 1, 3, ""},
		{"one vertex past the buffer", 2, 3, "element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes"},
		{"six vertices", 0, 6, "element 0 reads vertex buffer 0 to byte 128, the buffer has 96 bytes"},
		{"the largest first vertex", 1<<32 - 1, 3, "element 0 reads vertex buffer 0 to byte 103079215136, the buffer has 96 bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newBoundsFixture(t)
			err := dec.Submit(firstDraw(c.first, c.count))
			if c.text != "" {
				wantRefusedBeforePipeline(t, dec, dev, err, c.text)
				// The decoder still draws.
				mustSubmit(t, dec, plainDraw(3))
				wantCounts(t, dev, 1, 1)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
			if call := dev.draws[0]; call.First != int(c.first) || call.Count != int(c.count) {
				t.Fatalf("first %d count %d, want %d %d", call.First, call.Count, c.first, c.count)
			}
		})
	}
}

// TestBoundsOnlyWhenRequired verifies that a device that needs no bounds check gets the draws that the check
// refuses, as before: Direct3D 11 reads zeros for a vertex outside its buffer.
func TestBoundsOnlyWhenRequired(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	mustSubmit(t, dec, firstDraw(2, 3))
	mustSubmit(t, dec, firstDraw(0, 6))
	wantCounts(t, dev, 1, 2)

	for _, size := range []uint32{2, 4} {
		dec, dev := newIndexFixture(t, 0, size, 0, 1, 400)
		mustSubmit(t, dec, indexedDraw(3, 0))
		wantCounts(t, dev, 1, 1)
		if call := dev.draws[0]; call.IndexSize != int(size) || call.Count != 3 {
			t.Fatalf("index size %d count %d, want %d 3", call.IndexSize, call.Count, size)
		}
	}
}

// TestBoundsIndexedDraw checks the vertices of a draw with indexes, for both index sizes: the last vertex is
// the largest index plus the index bias. A 4-byte draw without a bias below 0 gets the check too.
func TestBoundsIndexedDraw(t *testing.T) {
	cases := []struct {
		name string
		idx  []uint32
		bias int32
		text string
	}{
		{"the last vertex of the buffer", []uint32{0, 1, 3}, 0, ""},
		{"one vertex past the buffer", []uint32{0, 1, 4}, 0, "element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes"},
		{"the first index is the largest", []uint32{9, 1, 2}, 0, "element 0 reads vertex buffer 0 to byte 224, the buffer has 96 bytes"},
		{"the bias moves a vertex to the end", []uint32{0, 1, 2}, 1, ""},
		{"the bias moves a vertex past the end", []uint32{0, 1, 2}, 2, "element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes"},
		{"the bias moves the vertices into the buffer", []uint32{5, 6, 7}, -4, ""},
		{"the bias moves a vertex below 0", []uint32{5, 6, 3}, -4, "index 3 plus the index bias -4 is below 0"},
		{"a large index", []uint32{0, 1, 60000}, 0, "element 0 reads vertex buffer 0 to byte 1440008, the buffer has 96 bytes"},
	}
	for _, size := range []uint32{2, 4} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%d bytes, %s", size, c.name), func(t *testing.T) {
				dec, dev := newIndexFixture(t, 0, size, c.idx...)
				dev.boundsCheck = true
				err := dec.Submit(indexedDraw(3, c.bias))
				if c.text != "" {
					wantRefusedBeforePipeline(t, dec, dev, err, c.text)
					return
				}
				if err != nil {
					t.Fatalf("submit: %v", err)
				}
				wantCounts(t, dev, 1, 1)
				if call := dev.draws[0]; call.IndexSize != int(size) || call.BaseVertex != int(c.bias) || call.Count != 3 {
					t.Fatalf("index size %d bias %d count %d, want %d %d 3", call.IndexSize, call.BaseVertex, call.Count, size, c.bias)
				}
			})
		}
	}
}

// TestBoundsIndexesOfTheDraw verifies that the check reads only the indexes of the draw: the bytes at the
// index offset, for the count of the draw. An index before or after them names any vertex.
func TestBoundsIndexesOfTheDraw(t *testing.T) {
	for _, size := range []uint32{2, 4} {
		dec, dev := newDrawFixture(t, "")
		dev.boundsCheck = true
		data := indexBytes(size, 50000, 0, 1, 2, 50000)
		mustCreateResource(t, dec, bufArgs(4, uint32(len(data))))
		putBytes(t, dec, bufBox(4, 0, uint32(len(data))), data)
		mustSubmit(t, dec, flat(setIndexBufferCmd(4, size, size), indexedDraw(3, 0)))
		wantCounts(t, dev, 1, 1)
		wantCommandErr(t, dec.Submit(indexedDraw(4, 0)), 0, "DRAW_VBO", "element 0 reads vertex buffer 0 to byte 1200008")
		mustSubmit(t, dec, flat(setIndexBufferCmd(4, size, 0), indexedDraw(1, -49997)))
		wantCounts(t, dev, 1, 2)
	}
}

// TestBoundsCutIndex verifies that the 4-byte index 0xFFFFFFFF names no vertex. It ends a primitive on each
// device, so the check takes the smallest and the largest of the other indexes. A draw of such indexes only
// reads no vertex, and it runs.
func TestBoundsCutIndex(t *testing.T) {
	const cut = 0xFFFFFFFF
	cases := []struct {
		name string
		idx  []uint32
		bias int32
		text string
	}{
		{"a cut index and vertices of the buffer", []uint32{cut, 0, 3}, 0, ""},
		{"a cut index at the end", []uint32{0, 3, cut}, 0, ""},
		{"only cut indexes", []uint32{cut, cut, cut}, 0, ""},
		{"only cut indexes with a bias", []uint32{cut, cut, cut}, 7, ""},
		{"only cut indexes with a bias below 0", []uint32{cut, cut, cut}, -7, ""},
		{"a cut index with a bias", []uint32{cut, 1, 2}, -1, ""},
		{"a cut index and a vertex past the buffer", []uint32{cut, 4, 0}, 0, "element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes"},
		{"the index before the cut index", []uint32{cut - 1, 0, 1}, 0, "element 0 reads vertex buffer 0 to byte 103079215064, the buffer has 96 bytes"},
		{"a sum above 32 bits", []uint32{cut - 1, 0, 1}, 2, "index 4294967294 plus the index bias 2 is above 4294967295"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newIndexFixture(t, 0, 4, c.idx...)
			dev.boundsCheck = true
			err := dec.Submit(indexedDraw(3, c.bias))
			if c.text != "" {
				wantRefusedBeforePipeline(t, dec, dev, err, c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
			// The device reads the indexes of the guest, with the cut index.
			if call := dev.draws[0]; call.IndexSize != 4 || call.IndexOffset != 0 || call.BaseVertex != int(c.bias) {
				t.Fatalf("index size %d offset %d bias %d, want 4 0 %d", call.IndexSize, call.IndexOffset, call.BaseVertex, c.bias)
			}
		})
	}

	lo, hi, reads := vertexIndexRange(indexBytes(4, cut, cut), 4)
	if reads {
		t.Errorf("cut indexes only: range %d to %d, want no vertex", lo, hi)
	}
	lo, hi, reads = vertexIndexRange(indexBytes(4, cut, 9, 4, cut, 6), 4)
	if !reads || lo != 4 || hi != 9 {
		t.Errorf("range %d to %d and the flag %t, want 4 to 9", lo, hi, reads)
	}
	if _, _, reads = vertexIndexRange(nil, 4); reads {
		t.Error("no index: want no vertex")
	}
}

// TestBoundsVertex65535 verifies the 2-byte index 65535. The decoder gives the device 4-byte indexes for it,
// and there 65535 is the vertex 65535. So the check counts that vertex: a buffer without it refuses the draw,
// and a buffer with it draws with the 4-byte indexes, as TestDrawCutIndex and TestDrawVertex65535 show for a
// device without the check.
func TestBoundsVertex65535(t *testing.T) {
	t.Run("the buffer lacks the vertex", func(t *testing.T) {
		dec, dev := newIndexFixture(t, 0, 2, 65535, 1, 2)
		dev.boundsCheck = true
		wantRefusedBeforePipeline(t, dec, dev, dec.Submit(indexedDraw(3, 0)),
			"element 0 reads vertex buffer 0 to byte 1572848, the buffer has 96 bytes")
		// Each index is 65535.
		dec, dev = newIndexFixture(t, 0, 2, 65535, 65535, 65535)
		dev.boundsCheck = true
		wantRefusedBeforePipeline(t, dec, dev, dec.Submit(indexedDraw(3, 0)),
			"element 0 reads vertex buffer 0 to byte 1572848, the buffer has 96 bytes")
	})
	t.Run("the bias moves the vertex into the buffer", func(t *testing.T) {
		dec, dev := newIndexFixture(t, 0, 2, 65535, 65533, 65534)
		dev.boundsCheck = true
		mustSubmit(t, dec, indexedDraw(3, -65532))
		wantCounts(t, dev, 1, 1)
		if call := dev.draws[0]; call.IndexSize != 4 || call.IndexOffset != 0 || call.BaseVertex != -65532 {
			t.Fatalf("index size %d offset %d bias %d, want 4 0 -65532", call.IndexSize, call.IndexOffset, call.BaseVertex)
		}
	})
	for _, c := range []struct {
		name  string
		bytes uint32
		text  string
	}{
		{"the buffer holds the vertex", 65536 * 24, ""},
		{"the buffer ends one byte before the end of the vertex", 65536*24 - 1, "element 1 reads vertex buffer 0 to byte 1572864, the buffer has 1572863 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newIndexFixture(t, 0, 2, 65535, 1, 2)
			dev.boundsCheck = true
			mustCreateResource(t, dec, bufArgs(9, c.bytes))
			mustSubmit(t, dec, setVertexBuffersCmd([3]uint32{24, 0, 9}))
			err := dec.Submit(indexedDraw(3, 0))
			if c.text != "" {
				wantRefusedBeforePipeline(t, dec, dev, err, c.text)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
			call := dev.draws[0]
			if call.IndexSize != 4 || call.IndexOffset != 0 || call.Count != 3 {
				t.Fatalf("index size %d offset %d count %d, want 4 0 3", call.IndexSize, call.IndexOffset, call.Count)
			}
			name := bufName(t, call.IndexBuffer)
			if callIndex(dev.calls, name+" update off=0 data=ff ff 00 00 01 00 00 00 02 00 00 00") < 0 {
				t.Fatalf("calls %q: want the 4-byte indexes in %s", dev.calls, name)
			}
		})
	}
}

// instanceFixture returns a bounds fixture with two vertex buffers. The buffer 0 holds the element 0 of each
// vertex, as in newBoundsFixture. The buffer 1 is the resource 9 of size bytes with the stride, and the element
// 1 reads 16 bytes of it with the divisor.
func instanceFixture(t *testing.T, size, stride, divisor uint32) (*Decoder, *drawDevice) {
	t.Helper()
	dec, dev := newBoundsFixture(t)
	mustCreateResource(t, dec, bufArgs(9, size))
	mustSubmit(t, dec, flat(
		vertexElementsCmd(8, [4]uint32{0, 0, 0, proto.FormatR32G32Float}, [4]uint32{0, divisor, 1, proto.FormatR32G32B32A32Float}),
		bindObjCmd(proto.ObjectVertexElements, 8),
		setVertexBuffersCmd([3]uint32{24, 0, 2}, [3]uint32{stride, 0, 9})))
	return dec, dev
}

// TestBoundsInstances checks the instances of a draw: with the divisor d, the instance i reads the element
// i / d of its buffer, so the last element is (instances - 1) / d. The buffer 1 holds two elements. The
// vertices of the draw do not change the element.
func TestBoundsInstances(t *testing.T) {
	const past = "element 1 reads vertex buffer 1 to byte 48, the buffer has 32 bytes"
	cases := []struct {
		name               string
		divisor, instances uint32
		text               string
	}{
		{"no instance count draws one instance", 1, 0, ""},
		{"one instance", 1, 1, ""},
		{"two instances", 1, 2, ""},
		{"three instances", 1, 3, past},
		{"divisor 2, four instances", 2, 4, ""},
		{"divisor 2, five instances", 2, 5, past},
		{"divisor 3, six instances", 3, 6, ""},
		{"divisor 3, seven instances", 3, 7, past},
		{"the largest divisor and the most instances", 65536, 65536, ""},
		{"a divisor above the largest", 1 << 30, 65536, ""},
		{"divisor 32768 and the most instances", 32768, 65536, ""},
		{"divisor 32767 and the most instances", 32767, 65536, past},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := instanceFixture(t, 32, 16, c.divisor)
			err := dec.Submit(instancedDraw(3, c.instances))
			if c.text != "" {
				wantRefusedBeforePipeline(t, dec, dev, err, c.text)
				mustSubmit(t, dec, instancedDraw(3, 1))
				wantCounts(t, dev, 1, 1)
				return
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			wantCounts(t, dev, 1, 1)
			if call := dev.draws[0]; call.Instances != int(max(c.instances, 1)) || len(call.VertexBuffers) != 2 {
				t.Fatalf("%d instances and %d vertex buffers, want %d and 2", call.Instances, len(call.VertexBuffers), max(c.instances, 1))
			}
		})
	}

	// The buffer of the vertices keeps its own check, and the largest index does not count for the instances.
	dec, dev := instanceFixture(t, 32, 16, 1)
	wantRefusedBeforePipeline(t, dec, dev, dec.Submit(drawCmd(2, 3, 4, 0, 2, 0, 0, 0, 0, 0, 0, 0)),
		"element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes")
	mustSubmit(t, dec, drawCmd(1, 3, 4, 0, 2, 0, 0, 0, 0, 0, 0, 0)) // the vertices 1 to 3, two instances
	wantCounts(t, dev, 1, 1)
}

// TestBoundsStrideZero checks a buffer with the stride 0: each vertex and each instance reads its element 0,
// so the count of the draw does not matter, and the buffer must hold that one element.
func TestBoundsStrideZero(t *testing.T) {
	for _, divisor := range []uint32{0, 1, 5} {
		dec, dev := instanceFixture(t, 16, 0, divisor)
		mustSubmit(t, dec, instancedDraw(3, 200))
		mustSubmit(t, dec, firstDraw(1, 3))
		wantCounts(t, dev, 1, 2)

		dec, dev = instanceFixture(t, 15, 0, divisor)
		wantRefusedBeforePipeline(t, dec, dev, dec.Submit(instancedDraw(3, 1)),
			"element 1 reads vertex buffer 1 to byte 16, the buffer has 15 bytes")
	}

	// The buffer of the vertices with the stride 0: a draw of any vertices reads the vertex 0.
	dec, dev := newBoundsFixture(t)
	mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{0, 0, 2}), firstDraw(1000, 300)))
	wantCounts(t, dev, 1, 1)
	for _, size := range []uint32{2, 4} {
		dec, dev := newIndexFixture(t, 0, size, 7, 60000, 9)
		dev.boundsCheck = true
		mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{0, 72, 2}), indexedDraw(3, 0)))
		wantCounts(t, dev, 1, 1)
		wantCommandErr(t, dec.Submit(flat(setVertexBuffersCmd([3]uint32{0, 76, 2}), indexedDraw(3, 0))), 1, "DRAW_VBO",
			"element 1 reads vertex buffer 0 to byte 100, the buffer has 96 bytes")
	}
}

// TestBoundsOffsets checks that the offset of the binding and the offset of the element count: the last byte
// of an element is at the binding offset + the stride times the vertex + the element offset + its size.
func TestBoundsOffsets(t *testing.T) {
	dec, dev := newBoundsFixture(t)
	// With the binding offset 24, the buffer holds the vertices 0 to 2.
	mustSubmit(t, dec, flat(setVertexBuffersCmd([3]uint32{24, 24, 2}), plainDraw(3)))
	wantCounts(t, dev, 1, 1)
	wantCommandErr(t, dec.Submit(firstDraw(1, 3)), 0, "DRAW_VBO", "element 0 reads vertex buffer 0 to byte 104, the buffer has 96 bytes")

	// The element 1 ends 24 bytes after the start of its vertex, and the element 0 ends after 8 bytes. A
	// buffer of 95 bytes holds the element 0 of the vertex 3 and not its element 1.
	dec, dev = newBoundsFixture(t)
	mustCreateResource(t, dec, bufArgs(9, 95))
	mustSubmit(t, dec, setVertexBuffersCmd([3]uint32{24, 0, 9}))
	wantRefusedBeforePipeline(t, dec, dev, dec.Submit(firstDraw(1, 3)),
		"element 1 reads vertex buffer 0 to byte 96, the buffer has 95 bytes")
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)

	// A draw of no vertices reads nothing, and it is no draw.
	mustSubmit(t, dec, firstDraw(1000, 0))
	wantCounts(t, dev, 1, 1)
}

// TestBoundsLastVertex checks the largest vertex of a draw without the buffers.
func TestBoundsLastVertex(t *testing.T) {
	dec, _ := newIndexFixture(t, 0, 4, 10, 0xFFFFFFFF, 30)
	for _, c := range []struct {
		p     drawArgs
		last  int64
		reads bool
	}{
		{drawArgs{first: 5, count: 3}, 7, true},
		{drawArgs{first: 1<<32 - 1, count: 1 << 20}, 1<<32 + 1<<20 - 2, true},
		{drawArgs{count: 0}, 0, false},
		{drawArgs{indexed: true, count: 3}, 30, true},
		{drawArgs{indexed: true, count: 3, bias: -10}, 20, true},
		{drawArgs{indexed: true, count: 2, bias: 5}, 15, true},
		{drawArgs{indexed: true, count: 0}, 0, false},
	} {
		last, reads, err := dec.lastVertex(c.p)
		if err != nil || last != c.last || reads != c.reads {
			t.Errorf("%+v: last %d, reads %t, error %v, want %d %t", c.p, last, reads, err, c.last, c.reads)
		}
	}
	if _, _, err := dec.lastVertex(drawArgs{indexed: true, count: 4}); err == nil || !strings.Contains(err.Error(), "the indexes of the draw end at byte 16") {
		t.Errorf("four indexes: error %v, want the end of the index buffer", err)
	}
}
