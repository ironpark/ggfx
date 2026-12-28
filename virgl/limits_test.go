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

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
)

// The decoder shares each limit below with gpu3d, with Mesa in the guest, or with the set of Caps. So each
// test tries the largest value and one more. The decoder accepts only the first, and so does gpu3d where it
// has the limit.

func TestSharedTextureSide(t *testing.T) {
	for _, side := range []int{8192, 8193} {
		desc := gpu3d.TextureDesc{Width: side, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}
		dec, _ := newFakeDecoder(t)
		err := dec.CreateResource(texArgs(1, proto.FormatR8G8B8A8Unorm, uint32(side), 1))
		want := side == 8192
		if (desc.Validate() == nil) != want || (err == nil) != want {
			t.Fatalf("side %d: gpu3d accepts %t and virgl accepts %t, want %t for both", side, desc.Validate() == nil, err == nil, want)
		}
	}
}

func TestSharedVertexStride(t *testing.T) {
	buf, err := newFakeDevice().NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	if err != nil {
		t.Fatal(err)
	}
	for _, stride := range []int{2048, 2052} {
		desc := gpu3d.VertexBuffer{Buffer: buf, Stride: stride}
		dec, _ := newFakeDecoder(t)
		err := dec.Submit(setVertexBuffersCmd([3]uint32{uint32(stride), 0, 2}))
		want := stride == 2048
		if (desc.Validate() == nil) != want || (err == nil) != want {
			t.Fatalf("stride %d: gpu3d accepts %t and virgl accepts %t, want %t for both", stride, desc.Validate() == nil, err == nil, want)
		}
	}
}

func TestSharedAttributeCount(t *testing.T) {
	for _, n := range []int{16, 17} {
		attrs := make([]gpu3d.Attribute, n)
		for i := range attrs {
			attrs[i] = gpu3d.Attribute{Slot: i, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F}
		}
		desc := gpu3d.PipelineDesc{VertexSource: "x", FragmentSource: "x", VertexEntry: "vs_main", FragmentEntry: "fs_main", Attributes: attrs}
		err := createCmd(newContextTable(), proto.ObjectVertexElements, veWords(7, n, proto.FormatR32G32Float))
		want := n == 16
		if (desc.Validate() == nil) != want || (err == nil) != want {
			t.Fatalf("%d attributes: gpu3d accepts %t and virgl accepts %t, want %t for both",
				n, desc.Validate() == nil, err == nil, want)
		}
	}
}

func TestSharedHLSLSize(t *testing.T) {
	saved := nagaTranslate
	t.Cleanup(func() { nagaTranslate = saved })
	for _, n := range []int{maxShaderBytes, maxShaderBytes + 1} {
		text := strings.Repeat("a", n)
		desc := gpu3d.PipelineDesc{VertexSource: text, FragmentSource: "x", VertexEntry: "vs_main", FragmentEntry: "fs_main"}
		nagaTranslate = func(string, ir.ShaderStage, string) (string, map[string]string, error) {
			return text, map[string]string{"vs_main": "vs_main"}, nil
		}
		_, _, err := compileHLSL(validVertexWGSL, ir.StageVertex, "vs_main")
		want := n == maxShaderBytes
		if (desc.Validate() == nil) != want || (err == nil) != want {
			t.Fatalf("%d bytes of HLSL: gpu3d accepts %t and virgl accepts %t, want %t for both",
				n, desc.Validate() == nil, err == nil, want)
		}
	}
}

func TestSharedConstantBytes(t *testing.T) {
	dev := newFakeDevice()
	tex, err := dev.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
	if err != nil {
		t.Fatal(err)
	}
	pipe := &drawPipeline{dev: dev, name: "pipeline1"}
	for _, n := range []int{65536, 65552} {
		call := gpu3d.DrawCall{Target: tex, Pipeline: pipe, VSConstants: make([]byte, n)}
		dec, _ := newFakeDecoder(t)
		err := dec.Submit(setConstantCmd(0, 0, make([]uint32, n/4)...))
		want := n == 65536
		if (call.Validate() == nil) != want || (err == nil) != want {
			t.Fatalf("%d bytes of constants: gpu3d accepts %t and virgl accepts %t, want %t for both",
				n, call.Validate() == nil, err == nil, want)
		}
	}
}

// TestSharedVaryings checks that two shaders can use as many varyings as Mesa reports to a guest, and not
// one more. Mesa also reports this number for a set with fewer vertex outputs.
func TestSharedVaryings(t *testing.T) {
	limit := recordedLimit(t, "GL_MAX_VARYING_VECTORS")
	vs, fs := varyingsPair(limit)
	if _, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil); err != nil {
		t.Fatalf("%d varyings: %v", limit, err)
	}
	vs, fs = varyingsPair(limit + 1)
	_, err := translatePair(mustParseShader(t, vs), mustParseShader(t, fs), nil, nil, nil)
	wantError(t, err, fmt.Sprintf("at most %d", limit))
}

// TestSharedVertexVectors checks that 4095 constant vectors of a vertex shader fill the caps limit
// with the sys vector after them: 4095 * 16 + 16 is the fragment limit of 65536 bytes.
func TestSharedVertexVectors(t *testing.T) {
	_, v2 := Caps("ggfx")
	vertex := capsWord(t, v2, 832)
	if vertex != 16*4095 {
		t.Fatalf("max_const_buffer_size[vertex] %d, want 16 * 4095", vertex)
	}
	if fragment := capsWord(t, v2, 836); vertex+16 != fragment {
		t.Fatalf("vertex limit %d plus the sys vector is not the fragment limit %d", vertex, fragment)
	}
	if _, err := translatePair(mustParseShader(t, lastConstantVS(4095)), mustParseShader(t, varyingFS), nil, nil, nil); err != nil {
		t.Fatalf("4095 vectors: %v", err)
	}
	_, err := translatePair(mustParseShader(t, lastConstantVS(4096)), mustParseShader(t, varyingFS), nil, nil, nil)
	wantError(t, err, "at most 4095")
}
