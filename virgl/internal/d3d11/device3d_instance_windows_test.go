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

package d3d11

import (
	"encoding/binary"
	"image"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// instanceVertexSource moves the corner of LOC0 by the offset of LOC1 and passes the color of LOC2 on.
const instanceVertexSource = `
struct VSIn {
	float2 pos : LOC0;
	float2 off : LOC1;
	float3 col : LOC2;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos + i.off, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`

// uintVertexSource reads the unsigned integers of LOC1 and writes x, y, and w divided by 255 as the color.
const uintVertexSource = `
struct VSIn {
	float2 pos : LOC0;
	uint4 val : LOC1;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos, 0.0, 1.0);
	o.col = float3(i.val.x, i.val.y, i.val.w) / 255.0;
	return o;
}
`

// instanceCell is the side of one cell of the instance tests, in texels. A cell is 0.5 wide in clip space.
const instanceCell = drawSize / 4

// Colors of the instance tests.
var (
	instanceRed   = [3]float32{1, 0, 0}
	instanceGreen = [3]float32{0, 1, 0}
)

// floatBuffer creates a vertex buffer that holds the little-endian floats v.
func floatBuffer(t *testing.T, d *Device3D, v ...float32) *buffer3D {
	t.Helper()

	b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 4 * len(v), Usage: gpu3d.UsageVertex})
	data := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(data[4*i:], math.Float32bits(f))
	}
	if err := b.Update(0, data); err != nil {
		t.Fatal(err)
	}
	return b
}

// cellCorners returns the six corners of the two triangles of cell (0, 0), the top left cell.
func cellCorners() []float32 {
	return []float32{-1, 1, -0.5, 1, -1, 0.5, -1, 0.5, -0.5, 1, -0.5, 0.5}
}

// instancePipeline returns the pipeline of instanceVertexSource. Buffer 0 holds the corners, which are
// data of each vertex. Buffer 1 holds the offsets with the divisor offDiv. Buffer 2 holds the colors
// with the divisor colDiv.
func instancePipeline(offDiv, colDiv int) gpu3d.PipelineDesc {
	return gpu3d.PipelineDesc{
		VertexSource:   instanceVertexSource,
		FragmentSource: drawPixelHLSL,
		VertexEntry:    "main",
		FragmentEntry:  "main",
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Format: gpu3d.FormatRG32F, Divisor: offDiv},
			{Slot: 2, Buffer: 2, Format: gpu3d.FormatRGB32F, Divisor: colDiv},
		},
		Blend: gpu3d.Blend{WriteMask: 15},
	}
}

// instanceBindings binds the corners, the offsets, and the colors to the buffers 0, 1, and 2.
func instanceBindings(corners, offsets, colors gpu3d.Buffer) []gpu3d.VertexBuffer {
	return []gpu3d.VertexBuffer{
		{Buffer: corners, Stride: 8},
		{Buffer: offsets, Stride: 8},
		{Buffer: colors, Stride: 12},
	}
}

// cellsWant returns the texels of a target with the color of cells[i] in cell (i, row). Each other
// texel keeps the clear color.
func cellsWant(row int, cells ...[3]float32) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		col := x / instanceCell
		if y/instanceCell != row || col >= len(cells) {
			return clearTexel
		}
		c := cells[col]
		return [4]byte{round255(float64(c[0])), round255(float64(c[1])), round255(float64(c[2])), 255}
	}
}

// TestDevice3DDrawInstanced draws one cell four times. The offsets step once for each instance, and the
// colors step once for each two instances. The indexed draw gives two instances in the second row.
func TestDevice3DDrawInstanced(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		t.Run("draw", func(t *testing.T) {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			p := mustPipeline(t, d, instancePipeline(1, 2))
			corners := floatBuffer(t, d, cellCorners()...)
			offsets := floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0)
			colors := floatBuffer(t, d, 1, 0, 0, 0, 1, 0)
			c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
			c.Instances = 4
			mustDraw(t, d, c)
			requireImage(t, "four instances", readAll(t, target),
				cellsWant(0, instanceRed, instanceRed, instanceGreen, instanceGreen), 0)
		})
		t.Run("indexed", func(t *testing.T) {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			p := mustPipeline(t, d, instancePipeline(1, 1))
			corners := floatBuffer(t, d, -1, 1, -0.5, 1, -1, 0.5, -0.5, 0.5)
			offsets := floatBuffer(t, d, 0, -0.5, 0.5, -0.5)
			colors := floatBuffer(t, d, 0, 1, 0, 1, 0, 0)
			c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
			c.IndexBuffer = newIndexBuffer(t, d, []uint32{0, 1, 2, 2, 1, 3}, 2, 0)
			c.IndexSize = 2
			c.Instances = 2
			mustDraw(t, d, c)
			requireImage(t, "two indexed instances", readAll(t, target), cellsWant(1, instanceGreen, instanceRed), 0)
		})
	})
}

// TestDevice3DDrawOneInstance draws with per-instance data and Instances 0 and 1. Both draw instance 0.
func TestDevice3DDrawOneInstance(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, n := range []int{0, 1} {
			target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
			p := mustPipeline(t, d, instancePipeline(1, 1))
			corners := floatBuffer(t, d, cellCorners()...)
			offsets := floatBuffer(t, d, 0.5, 0)
			colors := floatBuffer(t, d, 0, 1, 0)
			c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
			c.Instances = n
			mustDraw(t, d, c)
			requireImage(t, "one instance", readAll(t, target), cellsWant(0, [3]float32{0.2, 0.4, 0.6}, instanceGreen), 0)
		}
	})
}

// TestDevice3DDrawInstanceRange refuses a draw whose instances read past the end of a buffer of
// per-instance data. The last instance i reads element i / d of an attribute with the divisor d.
func TestDevice3DDrawInstanceRange(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, instancePipeline(1, 2))
		corners := floatBuffer(t, d, cellCorners()...)
		offsets := floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0)
		colors := floatBuffer(t, d, 1, 0, 0, 0, 1, 0)
		c := baseCall(target, p, instanceBindings(corners, offsets, colors), 6)
		c.Instances = 4
		mustDraw(t, d, c)
		c.Instances = 5
		err := d.Draw(c)
		if err == nil || !strings.Contains(err.Error(), "DrawCall.VertexBuffers[1] needs 40 bytes, the buffer has 32") {
			t.Fatalf("Draw of 5 instances: %v, want the range error of buffer 1", err)
		}
		c.VertexBuffers[1].Buffer = floatBuffer(t, d, 0, 0, 0.5, 0, 1, 0, 1.5, 0, 0, -0.5, 0.5, -0.5)
		c.Instances = 6
		err = d.Draw(c)
		if err == nil || !strings.Contains(err.Error(), "DrawCall.VertexBuffers[2] needs 36 bytes, the buffer has 24") {
			t.Fatalf("Draw of 6 instances: %v, want the range error of buffer 2", err)
		}
	})
}

// TestDevice3DDrawRG16Uint reads two unsigned 16-bit integers. The shader gets the integers 40 and 80
// and the missing w component 1, so the color is (40, 80, 1) in bytes.
func TestDevice3DDrawRG16Uint(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		p := mustPipeline(t, d, gpu3d.PipelineDesc{
			VertexSource:   uintVertexSource,
			FragmentSource: drawPixelHLSL,
			VertexEntry:    "main",
			FragmentEntry:  "main",
			Attributes: []gpu3d.Attribute{
				{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
				{Slot: 1, Buffer: 1, Format: gpu3d.FormatRG16Uint},
			},
			Blend: gpu3d.Blend{WriteMask: 15},
		})
		corners := floatBuffer(t, d, cellCorners()...)
		vals := mustBuffer(t, d, gpu3d.BufferDesc{Size: 4, Usage: gpu3d.UsageVertex})
		if err := vals.Update(0, []byte{40, 0, 80, 0}); err != nil {
			t.Fatal(err)
		}
		// The stride 0 gives each vertex the same two integers.
		mustDraw(t, d, baseCall(target, p, []gpu3d.VertexBuffer{{Buffer: corners, Stride: 8}, {Buffer: vals, Stride: 0}}, 6))
		requireImage(t, "unsigned integers", readAll(t, target),
			inRect(image.Rect(0, 0, instanceCell, instanceCell), [4]byte{40, 80, 1, 255}, clearTexel), 0)
	})
}
