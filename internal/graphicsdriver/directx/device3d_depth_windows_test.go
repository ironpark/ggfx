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

package directx

import (
	"fmt"
	"image"
	"math"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/gpu3d"
)

// zVertexHLSL places each vertex at the depth of the first vertex constant.
const zVertexHLSL = `
cbuffer VSConstants : register(b0) {
	float4 zc;
};

struct VSIn {
	float2 pos : LOC0;
	float3 col : LOC1;
};

struct VSOut {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

VSOut main(VSIn i) {
	VSOut o;
	o.pos = float4(i.pos, zc.x, 1.0);
	o.col = i.col;
	return o;
}
`

var (
	black = [4]float32{0, 0, 0, 1}
	green = [4]float32{0, 1, 0, 1}
	red   = [4]float32{1, 0, 0, 1}

	blackTexel = [4]byte{0, 0, 0, 255}
	greenTexel = [4]byte{0, 255, 0, 255}
	redTexel   = [4]byte{255, 0, 0, 255}
)

// depthFixture holds a color target, a depth target of the same size, a pipeline that draws at the
// depth of a vertex constant in the color of a pixel constant, and the vertices of the full quad.
// The quad is counterclockwise, and the pipeline has FrontCCW, so the quad is a front face.
type depthFixture struct {
	d      *Device3D
	target *texture3D
	depth  *texture3D
	pipe   gpu3d.Pipeline
	quad   *buffer3D
}

// newDepthFixture creates the fixture on d. The depth target has the usage of the depth test only.
func newDepthFixture(t *testing.T, d *Device3D) *depthFixture {
	t.Helper()

	desc := drawPipelineDesc(biasPixelHLSL)
	desc.VertexHLSL = zVertexHLSL
	desc.FrontCCW = true
	return &depthFixture{
		d:      d,
		target: newDrawTarget(t, d, gpu3d.FormatRGBA8),
		depth:  newDepthTexture(t, d, drawSize, drawSize, gpu3d.UsageDepthStencil),
		pipe:   mustPipeline(t, d, desc),
		quad:   newVertexBuffer(t, d, quadList([3]float32{})),
	}
}

// newDepthTexture creates a depth texture of the size and the usage.
func newDepthTexture(t *testing.T, d *Device3D, w, h int, usage gpu3d.Usage) *texture3D {
	t.Helper()

	return mustTexture(t, d, gpu3d.TextureDesc{Width: w, Height: h, Format: gpu3d.FormatD24S8, Usage: usage})
}

// call returns the draw of the quad at the depth z in the color c with the state s.
func (f *depthFixture) call(z float32, c [4]float32, s gpu3d.DepthStencil) gpu3d.DrawCall {
	call := baseCall(f.target, f.pipe, triangleBindings(f.quad), 6)
	call.VSConstants = constBytes(16, z)
	call.FSConstants = constBytes(16, c[:]...)
	call.DepthTarget = f.depth
	call.DepthStencil = s
	return call
}

// draw draws the quad at the depth z in the color c with the state s.
func (f *depthFixture) draw(t *testing.T, z float32, c [4]float32, s gpu3d.DepthStencil) {
	t.Helper()

	mustDraw(t, f.d, f.call(z, c, s))
}

// clear clears the depth target with c and the color target with black.
func (f *depthFixture) clear(t *testing.T, c gpu3d.DepthStencilClear) {
	t.Helper()

	if err := f.depth.ClearDepthStencil(c); err != nil {
		t.Fatalf("ClearDepthStencil(%+v): %v", c, err)
	}
	clearTexture(t, f.target, black)
}

// depthTest returns the state of a depth test with the function fn and the depth write.
func depthTest(fn uint8, write bool) gpu3d.DepthStencil {
	return gpu3d.DepthStencil{DepthTest: true, DepthWrite: write, DepthFunc: fn}
}

// stencilTest returns the state of a stencil test with the same face on both sides. The masks are 0xff.
func stencilTest(face gpu3d.StencilFace, ref uint8) gpu3d.DepthStencil {
	return gpu3d.DepthStencil{StencilTest: true, Front: face, Back: face, ReadMask: 0xff, WriteMask: 0xff, StencilRef: ref}
}

// equalTo returns the stencil test that passes where the stored value is v. It changes no value.
func equalTo(v uint8) gpu3d.DepthStencil {
	return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareEqual}, v)
}

// requireStencil fails the test unless the stored stencil value of each texel is want(x, y). It
// draws green with EQUAL for each value of want, so the color target is black where no value matches.
func (f *depthFixture) requireStencil(t *testing.T, what string, values []uint8, want func(x, y int) uint8) {
	t.Helper()

	clearTexture(t, f.target, black)
	for _, v := range values {
		f.draw(t, 0, green, equalTo(v))
		got := readAll(t, f.target)
		requireImage(t, fmt.Sprintf("%s: value %#x", what, v), got, func(x, y int) [4]byte {
			if want(x, y) == v {
				return greenTexel
			}
			return blackTexel
		}, 0)
		clearTexture(t, f.target, black)
	}
}

// passes reports whether the compare function fn passes for the new value a and the stored value b.
func passes(fn uint8, a, b float64) bool {
	switch fn {
	case gpu3d.CompareLess:
		return a < b
	case gpu3d.CompareEqual:
		return a == b
	case gpu3d.CompareLEqual:
		return a <= b
	case gpu3d.CompareGreater:
		return a > b
	case gpu3d.CompareNotEqual:
		return a != b
	case gpu3d.CompareGEqual:
		return a >= b
	case gpu3d.CompareAlways:
		return true
	}
	return false
}

func TestDevice3DDepthTextureUsages(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, u := range []gpu3d.Usage{gpu3d.UsageDepthStencil, gpu3d.UsageSampled, gpu3d.UsageDepthStencil | gpu3d.UsageSampled} {
			tex := newDepthTexture(t, d, 16, 8, u)
			if (tex.dsv != nil) != (u&gpu3d.UsageDepthStencil != 0) {
				t.Errorf("usage %#x: depth view %v", u, tex.dsv)
			}
			if (tex.srv != nil) != (u&gpu3d.UsageSampled != 0) {
				t.Errorf("usage %#x: shader resource view %v", u, tex.srv)
			}
			if tex.rtv != nil {
				t.Errorf("usage %#x: a depth texture has a render target view", u)
			}
			r := image.Rect(0, 0, 16, 8)
			_, err := tex.Read(r, 64)
			requireDirectXError(t, "Read of a depth texture", err)
			requireDirectXError(t, "Update of a depth texture", tex.Update(r, make([]byte, 4*16*8), 64))
			requireDirectXError(t, "Clear of a depth texture", tex.Clear([4]float32{}))
		}
	})
}

func TestDevice3DDepthClearErrors(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		valid := gpu3d.DepthStencilClear{Depth: true, Z: 0.5}
		color := newDrawTarget(t, d, gpu3d.FormatRGBA8)
		requireDirectXError(t, "depth clear of a color texture", color.ClearDepthStencil(valid))
		sampled := newDepthTexture(t, d, 8, 8, gpu3d.UsageSampled)
		requireDirectXError(t, "depth clear of a texture without UsageDepthStencil", sampled.ClearDepthStencil(valid))
		depth := newDepthTexture(t, d, 8, 8, gpu3d.UsageDepthStencil)
		bad := gpu3d.DepthStencilClear{Depth: true, Z: 2}
		requireValidationError(t, depth.ClearDepthStencil(bad), bad.Validate())
		depth.Close()
		requireDirectXError(t, "depth clear of a closed texture", depth.ClearDepthStencil(valid))
	})
}

// TestDevice3DDepthFuncs stores the depths 0.25, 0.5, and 0.75 with ALWAYS, then tests the depth 0.5
// with each function and the depth write off.
func TestDevice3DDepthFuncs(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		for fn := gpu3d.CompareNever; fn <= gpu3d.CompareAlways; fn++ {
			for _, stored := range []float32{0.25, 0.5, 0.75} {
				f.clear(t, gpu3d.DepthStencilClear{Depth: true, Z: 1})
				f.draw(t, stored, black, depthTest(gpu3d.CompareAlways, true))
				f.draw(t, 0.5, green, depthTest(fn, false))
				want := blackTexel
				if passes(fn, 0.5, float64(stored)) {
					want = greenTexel
				}
				requireImage(t, fmt.Sprintf("function %d, stored %g", fn, stored), readAll(t, f.target), uniform(want), 0)
			}
		}
	})
}

// TestDevice3DDepthWrite draws at 0.25 with the depth write off, so LESS at 0.5 passes after it. With
// the depth write on, LESS at 0.5 fails.
func TestDevice3DDepthWrite(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		for _, write := range []bool{false, true} {
			f.clear(t, gpu3d.DepthStencilClear{Depth: true, Z: 1})
			f.draw(t, 0.25, red, depthTest(gpu3d.CompareLess, write))
			f.draw(t, 0.5, green, depthTest(gpu3d.CompareLess, true))
			want := greenTexel
			if write {
				want = redTexel
			}
			requireImage(t, fmt.Sprintf("write %t", write), readAll(t, f.target), uniform(want), 0)
		}
	})
}

// TestDevice3DDepthClear clears the depth and the stencil together, then each part alone. A clear of
// one part keeps the other part.
func TestDevice3DDepthClear(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		check := func(what string, z float32, s uint8) {
			t.Helper()
			clearTexture(t, f.target, black)
			f.draw(t, z-0.05, green, depthTest(gpu3d.CompareLess, false))
			requireImage(t, what+": below the depth", readAll(t, f.target), uniform(greenTexel), 0)
			clearTexture(t, f.target, black)
			f.draw(t, z+0.05, green, depthTest(gpu3d.CompareLess, false))
			requireImage(t, what+": above the depth", readAll(t, f.target), uniform(blackTexel), 0)
			f.requireStencil(t, what, []uint8{s, s + 1}, func(int, int) uint8 { return s })
		}
		f.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0x5a})
		check("both parts", 0.25, 0x5a)
		f.clear(t, gpu3d.DepthStencilClear{Stencil: true, Z: 0.9, S: 0x33})
		check("stencil only", 0.25, 0x33)
		f.clear(t, gpu3d.DepthStencilClear{Depth: true, Z: 0.75, S: 0x77})
		check("depth only", 0.75, 0x33)
	})
}

// readDepthBits returns the stored texels of the depth texture tex, row by row. A texel holds the depth in
// bits 0 to 23 and the stencil in bits 24 to 31. The copy goes through a staging texture, because Read
// refuses a depth texture, and Direct3D 11 copies a depth texture only as a whole.
func readDepthBits(t *testing.T, tex *texture3D) []uint32 {
	t.Helper()

	d := tex.dev
	w, h := tex.desc.Width, tex.desc.Height
	staging, err := d.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:          uint32(w),
		Height:         uint32(h),
		MipLevels:      1,
		ArraySize:      1,
		Format:         _DXGI_FORMAT_R24G8_TYPELESS,
		SampleDesc:     _DXGI_SAMPLE_DESC{Count: 1},
		Usage:          _D3D11_USAGE_STAGING,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
	}, nil)
	if err != nil {
		t.Fatalf("staging texture: %v", err)
	}
	defer staging.Release()
	d.context.CopyResource(unsafe.Pointer(staging), unsafe.Pointer(tex.tex))
	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := d.context.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		t.Fatalf("map of the staging texture: %v", err)
	}
	defer d.context.Unmap(unsafe.Pointer(staging), 0)
	out := make([]uint32, 0, w*h)
	for y := range h {
		out = append(out, unsafe.Slice((*uint32)(unsafe.Add(mapped.pData, y*int(mapped.RowPitch))), w)...)
	}
	return out
}

// depthBits returns the stored texel of the depth z and the stencil s. The depth is round(z * 0xffffff),
// as for a clear with ClearDepthStencilView. A value of z that is far from a tie gives the same texel for
// each rounding rule.
func depthBits(z float32, s uint8) uint32 {
	return uint32(math.Round(float64(z)*0xffffff)) | uint32(s)<<24
}

// requireDepthBits fails the test unless each texel of tex holds want.
func requireDepthBits(t *testing.T, what string, tex *texture3D, want uint32) {
	t.Helper()

	for i, got := range readDepthBits(t, tex) {
		if got != want {
			t.Fatalf("%s: texel %d is %#08x, want %#08x", what, i, got, want)
		}
	}
}

// TestDevice3DDepthClearBits reads the stored bits after each clear. A new depth texture holds zeros. A
// clear of one part keeps the other part, and the value of a part that is not selected has no effect.
// The cleared texture is larger than the 64 x 64 targets of the recordings, and its sides differ.
func TestDevice3DDepthClearBits(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, u := range []gpu3d.Usage{gpu3d.UsageDepthStencil, gpu3d.UsageDepthStencil | gpu3d.UsageSampled} {
			tex := newDepthTexture(t, d, 16, 8, u)
			requireDepthBits(t, fmt.Sprintf("new texture of usage %#x", u), tex, 0)
		}
		tex := newDepthTexture(t, d, 300, 70, gpu3d.UsageDepthStencil)
		for _, c := range []struct {
			clear gpu3d.DepthStencilClear
			want  uint32
		}{
			{gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0x5a}, depthBits(0.25, 0x5a)},
			{gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1, S: 0xff}, depthBits(1, 0xff)},
			{gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.75, S: 0x01}, depthBits(0.75, 0x01)},
			{gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.125, S: 0x80}, depthBits(0.125, 0x80)},
			{gpu3d.DepthStencilClear{Stencil: true, Z: 0.9, S: 0x33}, depthBits(0.125, 0x33)},
			{gpu3d.DepthStencilClear{Depth: true, Z: 0.625, S: 0x77}, depthBits(0.625, 0x33)},
			{gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0, S: 0}, 0},
		} {
			if err := tex.ClearDepthStencil(c.clear); err != nil {
				t.Fatalf("ClearDepthStencil(%+v): %v", c.clear, err)
			}
			requireDepthBits(t, fmt.Sprintf("%+v", c.clear), tex, c.want)
		}
	})
}

// boundPixelConstants returns the constant buffer of slot 0 of the pixel stage, or nil when none is
// bound. The reference that the call adds is released.
func boundPixelConstants(d *Device3D) *_ID3D11Buffer {
	var cb *_ID3D11Buffer
	_, _, _ = syscall.Syscall6(d.context.vtbl.PSGetConstantBuffers, 4, uintptr(unsafe.Pointer(d.context)),
		0, 1, uintptr(unsafe.Pointer(&cb)), 0, 0)
	if cb != nil {
		cb.Release()
	}
	return cb
}

// TestDevice3DDepthClearUnbinds clears between two draws. The clear leaves no depth view and no pixel
// constant buffer bound, and the draw after it gives the picture of the draw before it.
func TestDevice3DDepthClearUnbinds(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		f.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1})
		f.draw(t, 0.5, green, depthTest(gpu3d.CompareLess, false))
		before := readAll(t, f.target)
		f.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 1})
		if dsv := boundDepthView(d); dsv != nil {
			t.Error("a depth view stays bound after the clear")
		}
		if cb := boundPixelConstants(d); cb != nil {
			t.Error("a pixel constant buffer stays bound after the clear")
		}
		f.draw(t, 0.5, green, depthTest(gpu3d.CompareLess, false))
		requireImage(t, "draw after the clear", readAll(t, f.target), func(x, y int) [4]byte {
			i := 4 * (y*drawSize + x)
			return [4]byte(before[i : i+4])
		}, 0)
	})
}

// stencilOpCases lists each operation with its result for the stored values 0x00 and 0xff. The
// reference is 0x5a.
var stencilOpCases = []struct {
	name     string
	op       uint8
	from0    uint8
	from0xff uint8
}{
	{"KEEP", gpu3d.StencilKeep, 0x00, 0xff},
	{"ZERO", gpu3d.StencilZero, 0x00, 0x00},
	{"REPLACE", gpu3d.StencilReplace, 0x5a, 0x5a},
	{"INCR", gpu3d.StencilIncr, 0x01, 0xff},
	{"DECR", gpu3d.StencilDecr, 0x00, 0xfe},
	{"INCR_WRAP", gpu3d.StencilIncrWrap, 0x01, 0x00},
	{"DECR_WRAP", gpu3d.StencilDecrWrap, 0xff, 0xfe},
	{"INVERT", gpu3d.StencilInvert, 0xff, 0x00},
}

// TestDevice3DStencilOps applies each operation in each of its three positions to the stored values
// 0x00 and 0xff, and reads the result back with EQUAL.
func TestDevice3DStencilOps(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		positions := []struct {
			name  string
			state func(op uint8) gpu3d.DepthStencil
		}{
			{"fail", func(op uint8) gpu3d.DepthStencil {
				return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareNever, FailOp: op}, 0x5a)
			}},
			{"depth fail", func(op uint8) gpu3d.DepthStencil {
				s := stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, DepthFailOp: op}, 0x5a)
				s.DepthTest, s.DepthFunc = true, gpu3d.CompareNever
				return s
			}},
			{"pass", func(op uint8) gpu3d.DepthStencil {
				return stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: op}, 0x5a)
			}},
		}
		for _, p := range positions {
			for _, c := range stencilOpCases {
				for _, from := range []uint8{0x00, 0xff} {
					want := c.from0
					if from == 0xff {
						want = c.from0xff
					}
					what := fmt.Sprintf("%s %s from %#x", p.name, c.name, from)
					f.clear(t, gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.5, S: from})
					f.draw(t, 0.5, black, p.state(c.op))
					f.requireStencil(t, what, []uint8{want}, func(int, int) uint8 { return want })
				}
			}
		}
	})
}

// TestDevice3DStencilMasks tests the value mask and the write mask.
func TestDevice3DStencilMasks(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		f.clear(t, gpu3d.DepthStencilClear{Stencil: true, S: 0xf0})
		s := stencilTest(gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace}, 0x5a)
		s.WriteMask = 0x0f
		f.draw(t, 0, black, s)
		f.requireStencil(t, "write mask 0x0f", []uint8{0xfa}, func(int, int) uint8 { return 0xfa })

		for _, c := range []struct {
			ref, mask uint8
			pass      bool
		}{
			{0xf0, 0xff, false},
			{0xff, 0xf0, true},
			{0x0a, 0x0f, true},
			{0x0b, 0x0f, false},
			{0x00, 0x00, true},
		} {
			s := equalTo(c.ref)
			s.ReadMask = c.mask
			clearTexture(t, f.target, black)
			f.draw(t, 0, green, s)
			want := blackTexel
			if c.pass {
				want = greenTexel
			}
			requireImage(t, fmt.Sprintf("reference %#x mask %#x", c.ref, c.mask), readAll(t, f.target), uniform(want), 0)
		}
	})
}

// TestDevice3DStencilFaces draws a front face on the left half and a back face on the right half. The
// front face replaces with the reference on pass, and the back face inverts on fail.
func TestDevice3DStencilFaces(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		f.clear(t, gpu3d.DepthStencilClear{Stencil: true, S: 0x0f})
		corner := func(x, y float32) drawVertex { return drawVertex{x, y, 0, 0, 0} }
		halves := []drawVertex{
			// The left half, counterclockwise: a front face.
			corner(-1, -1), corner(0, -1), corner(-1, 1), corner(-1, 1), corner(0, -1), corner(0, 1),
			// The right half, clockwise: a back face.
			corner(0, -1), corner(0, 1), corner(1, -1), corner(1, -1), corner(0, 1), corner(1, 1),
		}
		vb := newVertexBuffer(t, d, halves)
		s := gpu3d.DepthStencil{
			StencilTest: true, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 0x5a,
			Front: gpu3d.StencilFace{Func: gpu3d.CompareAlways, PassOp: gpu3d.StencilReplace},
			Back:  gpu3d.StencilFace{Func: gpu3d.CompareNever, FailOp: gpu3d.StencilInvert},
		}
		call := f.call(0, black, s)
		call.VertexBuffers = triangleBindings(vb)
		call.Count = 12
		mustDraw(t, d, call)
		f.requireStencil(t, "faces", []uint8{0x5a, 0xf0}, func(x, _ int) uint8 {
			if x < drawSize/2 {
				return 0x5a
			}
			return 0xf0
		})
	})
}

// TestDevice3DDepthSample clears a depth texture to 0.25 and samples it. The sample is (0.25, 0, 0, 1).
func TestDevice3DDepthSample(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		depth := newDepthTexture(t, d, drawSize, drawSize, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
		if err := depth.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0xff}); err != nil {
			t.Fatal(err)
		}
		c, target := sampleCall(t, d, samplePixelHLSL, []gpu3d.TextureBinding{{Texture: depth, Sampler: nearestSampler(gpu3d.WrapClampToEdge)}})
		mustDraw(t, d, c)
		requireImage(t, "sampled depth", readAll(t, target), uniform([4]byte{64, 0, 0, 255}), 1)
	})
}

// boundDepthView returns the depth view that the device context holds, or nil when none is bound.
// The references that the call adds are released.
func boundDepthView(d *Device3D) *_ID3D11DepthStencilView {
	var rtv *_ID3D11RenderTargetView
	var dsv *_ID3D11DepthStencilView
	_, _, _ = syscall.Syscall6(d.context.vtbl.OMGetRenderTargets, 4, uintptr(unsafe.Pointer(d.context)),
		1, uintptr(unsafe.Pointer(&rtv)), uintptr(unsafe.Pointer(&dsv)), 0, 0)
	if rtv != nil {
		rtv.Release()
	}
	if dsv != nil {
		dsv.Release()
	}
	return dsv
}

func TestDevice3DDepthUnbinds(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		f := newDepthFixture(t, d)
		f.draw(t, 0.5, green, depthTest(gpu3d.CompareLess, true))
		if dsv := boundDepthView(d); dsv != nil {
			t.Fatal("a depth view stays bound after the draw")
		}
	})
}

func TestDevice3DDepthDrawErrors(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		d := openResourceDevice(t, opts)
		other := openResourceDevice(t, opts)
		f := newDepthFixture(t, d)
		closed := newDepthTexture(t, d, drawSize, drawSize, gpu3d.UsageDepthStencil)
		closed.Close()
		cases := []struct {
			name  string
			depth gpu3d.Texture
			fs    func() []gpu3d.TextureBinding
			want  string
		}{
			{"other size", newDepthTexture(t, d, drawSize, drawSize/2, gpu3d.UsageDepthStencil), nil, "64 x 32"},
			{"no depth usage", newDepthTexture(t, d, drawSize, drawSize, gpu3d.UsageSampled), nil, "UsageDepthStencil"},
			{"color texture", newDrawTarget(t, d, gpu3d.FormatRGBA8), nil, "UsageDepthStencil"},
			{"other device", newDepthTexture(t, other, drawSize, drawSize, gpu3d.UsageDepthStencil), nil, "not an open texture of this device"},
			{"closed", closed, nil, "not an open texture of this device"},
			{"sampled in the draw", nil, nil, "is DrawCall.DepthTarget"},
		}
		sampled := newDepthTexture(t, d, drawSize, drawSize, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				call := f.call(0.5, green, depthTest(gpu3d.CompareLess, true))
				if c.depth != nil {
					call.DepthTarget = c.depth
				} else {
					call.DepthTarget = sampled
					call.FSTextures = []gpu3d.TextureBinding{{Texture: sampled, Sampler: nearestSampler(gpu3d.WrapRepeat)}}
				}
				err := d.Draw(call)
				requireDirectXError(t, c.name, err)
				if err != nil && !strings.Contains(err.Error(), c.want) {
					t.Errorf("error %q does not hold %q", err, c.want)
				}
			})
		}
	})
}

// TestDevice3DStencilOpMap tests the Direct3D operation of each virgl stencil operation.
func TestDevice3DStencilOpMap(t *testing.T) {
	want := map[uint8]_D3D11_STENCIL_OP{
		gpu3d.StencilKeep:     _D3D11_STENCIL_OP_KEEP,
		gpu3d.StencilZero:     _D3D11_STENCIL_OP_ZERO,
		gpu3d.StencilReplace:  _D3D11_STENCIL_OP_REPLACE,
		gpu3d.StencilIncr:     _D3D11_STENCIL_OP_INCR_SAT,
		gpu3d.StencilDecr:     _D3D11_STENCIL_OP_DECR_SAT,
		gpu3d.StencilIncrWrap: _D3D11_STENCIL_OP_INCR,
		gpu3d.StencilDecrWrap: _D3D11_STENCIL_OP_DECR,
		gpu3d.StencilInvert:   _D3D11_STENCIL_OP_INVERT,
	}
	for op, w := range want {
		if got := stencilOp3D(op); got != w {
			t.Errorf("stencil operation %d: %d, want %d", op, got, w)
		}
	}
}
