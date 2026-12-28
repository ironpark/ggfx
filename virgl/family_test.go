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
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
)

// Limits of one decoder, as the tests of the family use them. A decoder holds 8192 objects, 1024
// shaders, and 16 MiB of announced shader text, and it caches 256 pipelines.
const (
	decoderObjects = 8192
	decoderShaders = 1024
	decoderText    = 16 << 20
	decoderPipes   = 256
)

// fillBlends creates n BLEND objects in d. Each sub-context of d holds 4096 of them.
func fillBlends(t *testing.T, d *Decoder, n int) {
	t.Helper()
	for i := range n {
		if i > 0 && i%4096 == 0 {
			sub := uint32(i / 4096)
			mustSubmit(t, d, cmdWords(proto.CmdCreateSubCtx, 0, sub))
			mustSubmit(t, d, cmdWords(proto.CmdSetSubCtx, 0, sub))
		}
		mustSubmit(t, d, blendCmd(uint32(i%4096+1), 0))
	}
}

// incompleteShaderCmd returns CREATE_OBJECT of a vertex shader that announces length bytes and sends
// four of them. The shader stays incomplete.
func incompleteShaderCmd(handle, length uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectShader,
		shaderWords(handle, proto.StageVertex, length, []uint32{0x20202020})...)
}

// newFamily returns a root and n-1 siblings of one family on a fake device.
func newFamily(t *testing.T, n int) []*Decoder {
	t.Helper()
	root, _ := newFakeDecoder(t)
	decs := []*Decoder{root}
	for len(decs) < n {
		decs = append(decs, mustSibling(t, root))
	}
	return decs
}

// TestFamilyLimitObjects verifies that four decoders at their own limit of objects fill the family
// limit, and that the next decoder gets the family error. The limit of one decoder stays.
func TestFamilyLimitObjects(t *testing.T) {
	decs := newFamily(t, 5)
	for _, d := range decs[:4] {
		fillBlends(t, d, decoderObjects)
	}
	last := decs[4]
	wantCommandErr(t, last.Submit(blendCmd(1, 0)), 0, "CREATE_OBJECT", "BLEND handle 1: the family holds 32768 objects, the limit is 32768")

	// The first decoder is at its own limit. Sub-context 2 is empty, so the own limit answers first.
	mustSubmit(t, decs[0], cmdWords(proto.CmdCreateSubCtx, 0, 2))
	mustSubmit(t, decs[0], cmdWords(proto.CmdSetSubCtx, 0, 2))
	wantCommandErr(t, decs[0].Submit(blendCmd(1, 0)), 0, "CREATE_OBJECT", "the connection holds 8192 objects, the limit is 8192")

	// A destroyed object and a closed decoder give their share back.
	mustSubmit(t, decs[0], cmdWords(proto.CmdSetSubCtx, 0, 1))
	mustSubmit(t, decs[0], cmdWords(proto.CmdDestroyObject, proto.ObjectBlend, 1))
	mustSubmit(t, last, blendCmd(1, 0))
	wantCommandErr(t, last.Submit(blendCmd(2, 0)), 0, "CREATE_OBJECT", "the family holds 32768 objects")
	decs[3].Close()
	for h := uint32(2); h <= 4001; h++ {
		mustSubmit(t, last, blendCmd(h, 0))
	}
}

// TestFamilyLimitShaders verifies the family limit of shader objects. Four decoders hold 1024
// incomplete shaders each, and the next decoder gets the family error.
func TestFamilyLimitShaders(t *testing.T) {
	decs := newFamily(t, 5)
	for _, d := range decs[:4] {
		for h := uint32(1); h <= decoderShaders; h++ {
			mustSubmit(t, d, incompleteShaderCmd(h, 8))
		}
	}
	wantCommandErr(t, decs[4].Submit(incompleteShaderCmd(1, 8)), 0, "CREATE_OBJECT", "SHADER handle 1: the family holds 4096 shaders, the limit is 4096")
	wantCommandErr(t, decs[0].Submit(incompleteShaderCmd(2000, 8)), 0, "CREATE_OBJECT", "the connection holds 1024 shaders, the limit is 1024")

	decs[2].Close()
	mustSubmit(t, decs[4], incompleteShaderCmd(1, 8))
}

// TestFamilyLimitShaderText verifies the family limit of announced shader text. Four decoders announce
// 16 MiB each, and the next decoder gets the family error.
func TestFamilyLimitShaderText(t *testing.T) {
	decs := newFamily(t, 5)
	const shaderBytes = 1 << 20
	for _, d := range decs[:4] {
		for h := uint32(1); h <= decoderText/shaderBytes; h++ {
			mustSubmit(t, d, incompleteShaderCmd(h, shaderBytes))
		}
	}
	wantCommandErr(t, decs[4].Submit(incompleteShaderCmd(1, shaderBytes)), 0, "CREATE_OBJECT",
		"SHADER handle 1: the incomplete shaders of the family would announce 68157440 bytes, the limit is 67108864")
	wantCommandErr(t, decs[0].Submit(incompleteShaderCmd(100, shaderBytes)), 0, "CREATE_OBJECT", "the limit is 16777216")

	// A shader that is small enough still fits when the family has room for it.
	decs[1].Close()
	mustSubmit(t, decs[4], incompleteShaderCmd(1, shaderBytes))
}

// submitDrawState submits the state of the draw fixture to d.
func submitDrawState(d *Decoder) error {
	for _, g := range drawGroups() {
		if err := d.Submit(g.words); err != nil {
			return err
		}
	}
	return nil
}

// drawVariants submits n draws to d with the vertex layouts from first to first+n-1. Each layout is a
// different pipeline key, so d compiles n pipelines. It returns the first error.
func drawVariants(d *Decoder, first, n int) error {
	for i := first; i < first+n; i++ {
		handle := uint32(100 + i)
		elems := vertexElementsCmd(handle, [4]uint32{uint32(4 * i), 0, 0, proto.FormatR32G32Float},
			[4]uint32{8, 0, 0, proto.FormatR32G32B32A32Float})
		if err := d.Submit(flat(elems, bindObjCmd(proto.ObjectVertexElements, handle), plainDraw(3))); err != nil {
			return err
		}
	}
	return nil
}

// TestFamilyLimitPipelines verifies the family limit of cached pipelines. Four decoders cache 256
// pipelines each, and the pipeline of the next decoder empties one of these caches.
func TestFamilyLimitPipelines(t *testing.T) {
	dev := newDrawDevice()
	root := newDecoder(dev)
	t.Cleanup(root.Close)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	decs := []*Decoder{root}
	for len(decs) < 5 {
		d := mustSibling(t, root)
		mustAttach(t, d, 1, 2)
		decs = append(decs, d)
	}
	for i, d := range decs {
		if err := submitDrawState(d); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
	}
	for i, d := range decs[:4] {
		if err := drawVariants(d, 0, decoderPipes); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
	}
	if len(dev.descs) != 4*decoderPipes {
		t.Fatalf("%d pipelines, want %d", len(dev.descs), 4*decoderPipes)
	}
	// The pipelines are a cache, so a full family closes the largest cache of
	// another decoder. The draw of the fifth decoder goes on.
	if err := drawVariants(decs[4], 0, 1); err != nil {
		t.Fatalf("draw of a fifth decoder in a full family: %v", err)
	}
	emptied := 0
	for _, d := range decs[:4] {
		if len(d.pipelines) == 0 {
			emptied++
		}
	}
	if emptied != 1 || root.fam.pipelines != 3*decoderPipes+1 {
		t.Fatalf("after the eviction: %d caches empty and %d pipelines in the family, want 1 and %d", emptied, root.fam.pipelines, 3*decoderPipes+1)
	}

	// A decoder at its own limit flushes its own cache and goes on.
	if err := drawVariants(decs[0], 300, 1); err != nil {
		t.Fatalf("draw of a full decoder: %v", err)
	}
	// The flush gave room to the next decoder. Closed decoders give back what they cached.
	if err := drawVariants(decs[4], 400, 1); err != nil {
		t.Fatalf("draw after the flush: %v", err)
	}
	decs[1].Close()
	decs[2].Close()
	decs[3].Close()
	if err := drawVariants(decs[4], 1, decoderPipes-1); err != nil {
		t.Fatalf("draw after three decoders closed: %v", err)
	}
}

// TestFamilyEvictsLargestCache fills the family with the caches 256, 256, 256, 255, and 1. The decoder with one
// pipeline keeps it, because the family closes the largest cache.
func TestFamilyEvictsLargestCache(t *testing.T) {
	dev := newDrawDevice()
	root := newDecoder(dev)
	t.Cleanup(root.Close)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	decs := []*Decoder{root}
	for len(decs) < 5 {
		d := mustSibling(t, root)
		mustAttach(t, d, 1, 2)
		decs = append(decs, d)
	}
	for i, n := range []int{decoderPipes, decoderPipes, decoderPipes, decoderPipes - 1, 1} {
		if err := submitDrawState(decs[i]); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
		if err := drawVariants(decs[i], 0, n); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
	}
	small := decs[4]
	if err := drawVariants(small, 1, 7); err != nil {
		t.Fatalf("draws of the small decoder in a full family: %v", err)
	}
	if n := len(small.pipelines); n != 8 {
		t.Fatalf("the small decoder caches %d pipelines, want 8", n)
	}
	total, emptied := 0, 0
	for _, d := range decs {
		total += len(d.pipelines)
		if len(d.pipelines) == 0 {
			emptied++
		}
	}
	if emptied != 1 || root.fam.pipelines != total {
		t.Fatalf("%d caches empty, and the family counts %d of %d pipelines; want 1 empty cache", emptied, root.fam.pipelines, total)
	}
}

// TestFamilyFailedPipelineDoesNotEvictLargestCache verifies that when the family pipeline cache is full,
// a draw whose pipeline creation fails does not close any sibling's live pipeline cache.
func TestFamilyFailedPipelineDoesNotEvictLargestCache(t *testing.T) {
	dev := newDrawDevice()
	root := newDecoder(dev)
	t.Cleanup(root.Close)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	decs := []*Decoder{root}
	for len(decs) < 5 {
		d := mustSibling(t, root)
		mustAttach(t, d, 1, 2)
		decs = append(decs, d)
	}
	for i, d := range decs {
		if err := submitDrawState(d); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
	}
	for i, d := range decs[:4] {
		if err := drawVariants(d, 0, decoderPipes); err != nil {
			t.Fatalf("decoder %d: %v", i, err)
		}
	}

	// Failing NewPipeline on the fifth decoder must leave all 4 sibling caches untouched.
	dev.fail["new-pipeline"] = true
	if err := drawVariants(decs[4], 0, 1); err == nil {
		t.Fatal("expected NewPipeline failure, got nil")
	}
	for i, d := range decs[:4] {
		if len(d.pipelines) != decoderPipes {
			t.Fatalf("sibling %d cache was evicted on failed draw: %d pipelines, want %d", i, len(d.pipelines), decoderPipes)
		}
	}
	if root.fam.pipelines != 4*decoderPipes {
		t.Fatalf("family pipeline count = %d, want %d", root.fam.pipelines, 4*decoderPipes)
	}

	// Once NewPipeline succeeds, one sibling cache is evicted as expected.
	dev.fail["new-pipeline"] = false
	if err := drawVariants(decs[4], 1, 1); err != nil {
		t.Fatalf("draw after recovery: %v", err)
	}
	if root.fam.pipelines != 3*decoderPipes+1 {
		t.Fatalf("family pipeline count after recovery = %d, want %d", root.fam.pipelines, 3*decoderPipes+1)
	}
}

// TestFamilyDecoderLimit verifies the limit on the open decoders of a family. The default is 64, and the
// option of the family changes it. A decoder that closes twice gives back one place.
func TestFamilyDecoderLimit(t *testing.T) {
	for _, c := range []struct {
		name  string
		limit int // 0 is the default
		want  int
	}{
		{"default", 0, 64},
		{"option", 3, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			dev := newFakeDevice()
			limit, err := familyLimit(c.limit)
			if err != nil {
				t.Fatal(err)
			}
			root := newRoot(dev, nil, limit)
			t.Cleanup(root.Close)
			var sibs []*Decoder
			for len(sibs) < c.want-1 {
				sibs = append(sibs, mustSibling(t, root))
			}
			_, err = root.NewSibling()
			wantErr(t, err, fmt.Sprintf("the limit is %d", c.want))

			sibs[0].Close()
			sibs[0].Close()
			mustSibling(t, root)
			_, err = root.NewSibling()
			wantErr(t, err, fmt.Sprintf("the limit is %d", c.want))
		})
	}
	if _, err := familyLimit(-1); err == nil {
		t.Fatal("a negative limit gave no error")
	}
}

// TestFamilyCountsFollowShader verifies that the family counts follow a shader through its life.
// The announced text counts while the shader is incomplete. The shader and object counts follow it.
func TestFamilyCountsFollowShader(t *testing.T) {
	decs := newFamily(t, 2)
	d, other, fam := decs[0], decs[1], decs[0].fam
	text := append([]byte(drawVS), 0)
	const split = 16
	first := cmdWords(proto.CmdCreateObject, proto.ObjectShader,
		shaderWords(1, proto.StageVertex, uint32(len(text)), packBytes(text[:split]))...)
	rest := cmdWords(proto.CmdCreateObject, proto.ObjectShader,
		shaderWords(1, proto.StageVertex, split|shaderContinue, packBytes(text[split:]))...)
	want := func(when string, objects, shaders, announced int) {
		t.Helper()
		got := fam.counts
		if got.objects != objects || got.shaders != shaders || got.text != announced {
			t.Fatalf("%s: family counts %d objects, %d shaders, %d text bytes; want %d, %d, %d",
				when, got.objects, got.shaders, got.text, objects, shaders, announced)
		}
	}

	mustSubmit(t, d, first)
	want("incomplete shader", 1, 1, len(text))
	mustSubmit(t, d, rest)
	want("complete shader", 1, 1, 0)
	mustSubmit(t, other, blendCmd(1, 0))
	want("two decoders", 2, 1, 0)
	mustSubmit(t, d, cmdWords(proto.CmdDestroyObject, proto.ObjectShader, 1))
	want("destroyed shader", 1, 0, 0)

	// A closed decoder gives back an incomplete shader.
	mustSubmit(t, d, first)
	want("second incomplete shader", 2, 1, len(text))
	d.Close()
	want("closed decoder", 1, 0, 0)
}
