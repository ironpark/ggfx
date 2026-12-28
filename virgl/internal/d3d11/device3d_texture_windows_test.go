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
	"bytes"
	"encoding/binary"
	"image"
	"math"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// sampleSide is the width and height of the sampled textures, in texels. Each texel covers
// 16 x 16 pixels of a 64 x 64 target when the coordinates run from 0 to 1.
const sampleSide = 4

// samplePixelHLSL samples texture 0 with sampler 0. The coordinates run from 0 to 1 over the target.
const samplePixelHLSL = `
Texture2D<float4> tex0 : register(t0);
SamplerState samp0 : register(s0);

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return tex0.Sample(samp0, i.pos.xy / 64.0);
}
`

// sampleWidePixelHLSL samples texture 1 with sampler 1. The coordinates run from -0.5 to 1.5.
const sampleWidePixelHLSL = `
Texture2D<float4> tex1 : register(t1);
SamplerState samp1 : register(s1);

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return tex1.Sample(samp1, i.pos.xy / 32.0 - 0.5);
}
`

// sampleBiasPixelHLSL samples texture 0 with a bias of 4 levels.
const sampleBiasPixelHLSL = `
Texture2D<float4> tex0 : register(t0);
SamplerState samp0 : register(s0);

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return tex0.SampleBias(samp0, i.pos.xy / 64.0, 4.0);
}
`

// sampleVertexSource reads texel (0, 0) of texture 0 in the vertex stage and passes it on as the color.
const sampleVertexSource = `
Texture2D<float4> tex0 : register(t0);
SamplerState samp0 : register(s0);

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
	o.pos = float4(i.pos, 0.0, 1.0);
	o.col = tex0.SampleLevel(samp0, float2(0.125, 0.125), 0.0).rgb;
	return o;
}
`

// rgbaTexels returns the 16 RGBA8 texels of the sampled texture. Texel i has distinct channels.
func rgbaTexels() []byte {
	p := make([]byte, 4*sampleSide*sampleSide)
	for i := range sampleSide * sampleSide {
		p[4*i+0] = byte(16 * i)
		p[4*i+1] = byte(255 - 16*i)
		p[4*i+2] = byte(64 + 8*i)
		p[4*i+3] = 255
	}
	return p
}

// halfOf returns the 16-bit float of a value that a half float holds exactly.
func halfOf(v float32) uint16 {
	switch v {
	case 0.25:
		return 0x3400
	case 0.5:
		return 0x3800
	case 0.75:
		return 0x3a00
	case 1:
		return 0x3c00
	}
	panic("halfOf: value has no entry")
}

// halfTexels returns the RGBA16F texels of the sampled texture. Each texel holds 0.25, 0.5, 0.75,
// and 1.
func halfTexels() []byte {
	p := make([]byte, 8*sampleSide*sampleSide)
	for i := range sampleSide * sampleSide {
		for c, v := range []float32{0.25, 0.5, 0.75, 1} {
			binary.LittleEndian.PutUint16(p[8*i+2*c:], halfOf(v))
		}
	}
	return p
}

// newSampled creates a 4 x 4 sampled texture of format f with the texels p.
func newSampled(t *testing.T, d *Device3D, f gpu3d.Format, p []byte) *texture3D {
	t.Helper()

	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: sampleSide, Height: sampleSide, Format: f, Usage: gpu3d.UsageSampled})
	if err := tex.Update(image.Rect(0, 0, sampleSide, sampleSide), p, sampleSide*f.Size()); err != nil {
		t.Fatalf("Update: %v", err)
	}
	return tex
}

// nearestSampler returns a sampler with nearest filters, the wrap w, and the default range of levels.
func nearestSampler(w gpu3d.Wrap) gpu3d.SamplerDesc {
	return gpu3d.SamplerDesc{WrapS: w, WrapT: w, WrapR: w, MaxLOD: 1000}
}

// sampleCall returns a draw of the full quad with the pixel shader ps and the fragment textures fs.
func sampleCall(t *testing.T, d *Device3D, ps string, fs []gpu3d.TextureBinding) (gpu3d.DrawCall, *texture3D) {
	t.Helper()

	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	p := mustPipeline(t, d, drawPipelineDesc(ps))
	vb := newVertexBuffer(t, d, quadList([3]float32{0, 0, 0}))
	c := baseCall(target, p, triangleBindings(vb), 6)
	c.FSTextures = fs
	return c, target
}

// texelAt returns texel (tx, ty) of 4 x 4 RGBA8 texels p.
func texelAt(p []byte, tx, ty int) [4]byte {
	i := 4 * (ty*sampleSide + tx)
	return [4]byte{p[i], p[i+1], p[i+2], p[i+3]}
}

func TestDevice3DTextureFormatsRoundTrip(t *testing.T) {
	d := newTestDevice3D(t)
	r8 := make([]byte, sampleSide*sampleSide)
	for i := range r8 {
		r8[i] = byte(10 + 15*i)
	}
	tests := []struct {
		name string
		f    gpu3d.Format
		p    []byte
	}{
		{"r8", gpu3d.FormatR8, r8},
		{"rgba16f", gpu3d.FormatRGBA16F, halfTexels()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tex := newSampled(t, d, tc.f, tc.p)
			got := readTexture(t, tex, image.Rect(0, 0, sampleSide, sampleSide), sampleSide*tc.f.Size())
			if !bytes.Equal(got, tc.p) {
				t.Fatalf("Read = % x, want % x", got, tc.p)
			}
			// A rectangle of one row with padding after each row reads the same texels.
			row := readTexture(t, tex, image.Rect(1, 2, 3, 3), 2*tc.f.Size()+3)
			n := tc.f.Size()
			want := tc.p[(2*sampleSide+1)*n : (2*sampleSide+3)*n]
			if !bytes.Equal(row[:2*n], want) {
				t.Fatalf("Read of row 2 = % x, want % x", row[:2*n], want)
			}
		})
	}
}

func TestDevice3DTextureFormatStride(t *testing.T) {
	d := newTestDevice3D(t)
	tex := mustTexture(t, d, gpu3d.TextureDesc{Width: sampleSide, Height: sampleSide, Format: gpu3d.FormatRGBA16F, Usage: gpu3d.UsageSampled})
	// A stride of 4 bytes for each texel is too short for RGBA16F.
	err := tex.Update(image.Rect(0, 0, sampleSide, sampleSide), make([]byte, 64), 4*sampleSide)
	requireD3D11Error(t, "Update with a short stride", err)
	_, err = tex.Read(image.Rect(0, 0, sampleSide, sampleSide), 4*sampleSide)
	requireD3D11Error(t, "Read with a short stride", err)
}

func TestDevice3DSampleNearest(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	c, target := sampleCall(t, d, samplePixelHLSL, []gpu3d.TextureBinding{{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)}})
	mustDraw(t, d, c)
	requireImage(t, "nearest", readAll(t, target), func(x, y int) [4]byte {
		return texelAt(p, x/16, y/16)
	}, 0)
}

func TestDevice3DSampleFormats(t *testing.T) {
	d := newTestDevice3D(t)
	r8 := make([]byte, sampleSide*sampleSide)
	for i := range r8 {
		r8[i] = byte(10 + 15*i)
	}
	tests := []struct {
		name string
		f    gpu3d.Format
		p    []byte
		want func(x, y int) [4]byte
	}{
		{"r8", gpu3d.FormatR8, r8, func(x, y int) [4]byte {
			return [4]byte{r8[(y/16)*sampleSide+x/16], 0, 0, 255}
		}},
		{"rgba16f", gpu3d.FormatRGBA16F, halfTexels(), uniform([4]byte{64, 128, 191, 255})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tex := newSampled(t, d, tc.f, tc.p)
			c, target := sampleCall(t, d, samplePixelHLSL, []gpu3d.TextureBinding{{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)}})
			mustDraw(t, d, c)
			requireImage(t, tc.name, readAll(t, target), tc.want, 0)
		})
	}
}

func TestDevice3DSampleWraps(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	// The coordinates run from -0.5 to 1.5, so pixel x reads texel x/8 - 2 before the wrap.
	wrap := func(w gpu3d.Wrap, v int) int {
		switch w {
		case gpu3d.WrapRepeat:
			return (v + sampleSide) % sampleSide
		case gpu3d.WrapClampToEdge:
			return min(max(v, 0), sampleSide-1)
		}
		return -1
	}
	tests := []struct {
		name  string
		wrapS gpu3d.Wrap
		wrapT gpu3d.Wrap
	}{
		{name: "repeat", wrapS: gpu3d.WrapRepeat, wrapT: gpu3d.WrapRepeat},
		{name: "clamp to edge", wrapS: gpu3d.WrapClampToEdge, wrapT: gpu3d.WrapClampToEdge},
		{name: "repeat s clamp t", wrapS: gpu3d.WrapRepeat, wrapT: gpu3d.WrapClampToEdge},
		{name: "clamp s repeat t", wrapS: gpu3d.WrapClampToEdge, wrapT: gpu3d.WrapRepeat},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := gpu3d.SamplerDesc{WrapS: tc.wrapS, WrapT: tc.wrapT, MaxLOD: 1000}
			c, target := sampleCall(t, d, sampleWidePixelHLSL, []gpu3d.TextureBinding{{}, {Texture: tex, Sampler: s}})
			mustDraw(t, d, c)
			requireImage(t, tc.name, readAll(t, target), func(x, y int) [4]byte {
				return texelAt(p, wrap(tc.wrapS, x/8-2), wrap(tc.wrapT, y/8-2))
			}, 0)
		})
	}
}

func TestDevice3DSampleBorder(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	s := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToBorder, WrapT: gpu3d.WrapClampToBorder, MaxLOD: 1000, Border: [4]float32{0.25, 0.5, 0.75, 1}}
	c, target := sampleCall(t, d, sampleWidePixelHLSL, []gpu3d.TextureBinding{{}, {Texture: tex, Sampler: s}})
	mustDraw(t, d, c)
	requireImage(t, "border", readAll(t, target), func(x, y int) [4]byte {
		tx, ty := x/8-2, y/8-2
		if tx < 0 || ty < 0 || tx >= sampleSide || ty >= sampleSide {
			return [4]byte{64, 128, 191, 255}
		}
		return texelAt(p, tx, ty)
	}, 0)
}

func TestDevice3DSampleLinear(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	s := gpu3d.SamplerDesc{MinFilter: gpu3d.FilterLinear, MagFilter: gpu3d.FilterLinear, MaxLOD: 1000, WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}
	c, target := sampleCall(t, d, samplePixelHLSL, []gpu3d.TextureBinding{{Texture: tex, Sampler: s}})
	mustDraw(t, d, c)
	// A filter keeps at least 8 bits of the texel fraction, so the tolerance is 2 of 255.
	requireImage(t, "linear", readAll(t, target), func(x, y int) [4]byte {
		return bilinear(p, x, y)
	}, 2)
}

// bilinear returns the linear blend of the 4 x 4 RGBA8 texels p at the center of pixel (x, y) of a
// 64 x 64 target, with the wrap clamp to edge. Texel i has its center at pixel 16i + 8.
func bilinear(p []byte, x, y int) [4]byte {
	u := (float64(x)+0.5)/16 - 0.5
	v := (float64(y)+0.5)/16 - 0.5
	x0, y0 := math.Floor(u), math.Floor(v)
	fx, fy := u-x0, v-y0
	clamp := func(i float64) int { return min(max(int(i), 0), sampleSide-1) }
	var out [4]byte
	for ch := range 4 {
		at := func(tx, ty float64) float64 { return float64(texelAt(p, clamp(tx), clamp(ty))[ch]) }
		top := at(x0, y0)*(1-fx) + at(x0+1, y0)*fx
		bottom := at(x0, y0+1)*(1-fx) + at(x0+1, y0+1)*fx
		out[ch] = byte(math.Round(top*(1-fy) + bottom*fy))
	}
	return out
}

func TestDevice3DSampleBias(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	// The texture is magnified by 16, so the level of detail is -4 without the bias. The bias of 4
	// in the shader and the bias of 0.5 in the sampler make it positive, so the min filter applies.
	tests := []struct {
		name    string
		ps      string
		bias    float32
		nearest bool // the draw reads the nearest texels
	}{
		{"no bias uses the mag filter", samplePixelHLSL, 0, false},
		{"shader bias uses the min filter", sampleBiasPixelHLSL, 0.5, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := gpu3d.SamplerDesc{MinFilter: gpu3d.FilterNearest, MagFilter: gpu3d.FilterLinear, LODBias: tc.bias, MaxLOD: 1000,
				WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}
			c, target := sampleCall(t, d, tc.ps, []gpu3d.TextureBinding{{Texture: tex, Sampler: s}})
			mustDraw(t, d, c)
			edge := readAll(t, target)[4*(24*drawSize+16):][:4]
			nearest := texelAt(p, 1, 1)
			if got := bytes.Equal(edge, nearest[:]); got != tc.nearest {
				t.Errorf("pixel (16, 24) = %v, nearest texel %v: nearest %v, want %v", edge, nearest, got, tc.nearest)
			}
		})
	}
}

func TestDevice3DSampleVertexStage(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	desc := drawPipelineDesc(drawPixelHLSL)
	desc.VertexSource = sampleVertexSource
	pipe := mustPipeline(t, d, desc)
	vb := newVertexBuffer(t, d, quadList([3]float32{0, 0, 0}))
	c := baseCall(target, pipe, triangleBindings(vb), 6)
	c.VSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)}}
	mustDraw(t, d, c)
	want := texelAt(p, 0, 0)
	requireImage(t, "vertex stage", readAll(t, target), uniform(want), 0)
}

// boundShaderResource returns the view in slot 0 of the pixel stage, or of the vertex stage when
// vertex is true. The reference that the call adds is released.
func boundShaderResource(d *Device3D, vertex bool) *_ID3D11ShaderResourceView {
	get := d.context.vtbl.PSGetShaderResources
	if vertex {
		get = d.context.vtbl.VSGetShaderResources
	}
	var v *_ID3D11ShaderResourceView
	_, _, _ = syscall.Syscall6(get, 4, uintptr(unsafe.Pointer(d.context)), 0, 1,
		uintptr(unsafe.Pointer(&v)), 0, 0)
	if v != nil {
		v.Release()
	}
	return v
}

func TestDevice3DSampleUnbinds(t *testing.T) {
	d := newTestDevice3D(t)
	tex := newSampled(t, d, gpu3d.FormatRGBA8, rgbaTexels())
	c, _ := sampleCall(t, d, samplePixelHLSL, []gpu3d.TextureBinding{{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)}})
	c.VSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)}}
	mustDraw(t, d, c)
	if v := boundShaderResource(d, false); v != nil {
		t.Error("the pixel stage keeps a shader resource after the draw")
	}
	if v := boundShaderResource(d, true); v != nil {
		t.Error("the vertex stage keeps a shader resource after the draw")
	}
}

func TestDevice3DSamplerCache(t *testing.T) {
	d := newTestDevice3D(t)
	tex := newSampled(t, d, gpu3d.FormatRGBA8, rgbaTexels())
	c, _ := sampleCall(t, d, samplePixelHLSL, nil)
	for i := range 3 {
		s := nearestSampler(gpu3d.WrapRepeat)
		s.LODBias = float32(i % 2)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: s}}
		mustDraw(t, d, c)
	}
	if n := len(d.samplers); n != 2 {
		t.Fatalf("the cache holds %d sampler states after 3 draws with 2 samplers, want 2", n)
	}
	for i := range maxStateCache + 1 {
		s := nearestSampler(gpu3d.WrapRepeat)
		s.MaxLOD = float32(i)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: s}}
		mustDraw(t, d, c)
		if n := len(d.samplers); n > maxStateCache {
			t.Fatalf("the cache holds %d sampler states, the limit is %d", n, maxStateCache)
		}
	}
}

// sampleTwoPixelHLSL samples texture 0 with sampler 0 on the left half of the target and texture 1
// with sampler 1 on the right half. The coordinates run from -0.5 to 1.5.
const sampleTwoPixelHLSL = `
Texture2D<float4> tex0 : register(t0);
SamplerState samp0 : register(s0);
Texture2D<float4> tex1 : register(t1);
SamplerState samp1 : register(s1);

struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	float2 uv = i.pos.xy / 32.0 - 0.5;
	float4 left = tex0.Sample(samp0, uv);
	float4 right = tex1.Sample(samp1, uv);
	return i.pos.x < 32.0 ? left : right;
}
`

// TestDevice3DSamplerCacheKeepsDrawStates fills the sampler cache to one state below the limit and
// then draws with two new sampler states in two fragment slots. The second state does not fit, so the
// cache is emptied. The cache must still hold both states of the draw, so the draw binds no released
// state. The test reads the cache directly, so it applies to a cache that empties itself when it is
// full. A cache with another eviction rule needs a new test.
func TestDevice3DSamplerCacheKeepsDrawStates(t *testing.T) {
	d := newTestDevice3D(t)
	p := rgbaTexels()
	tex := newSampled(t, d, gpu3d.FormatRGBA8, p)
	fill := func() {
		t.Helper()
		releaseCache(d.samplers)
		for i := range maxStateCache - 1 {
			s := nearestSampler(gpu3d.WrapRepeat)
			s.MaxLOD = float32(i)
			if _, err := d.stageSamplers([]gpu3d.TextureBinding{{Texture: tex, Sampler: s}}); err != nil {
				t.Fatalf("stageSamplers: %v", err)
			}
		}
		if n := len(d.samplers); n != maxStateCache-1 {
			t.Fatalf("the cache holds %d sampler states after the fill, want %d", n, maxStateCache-1)
		}
	}
	slots := []gpu3d.TextureBinding{
		{Texture: tex, Sampler: nearestSampler(gpu3d.WrapClampToEdge)},
		{Texture: tex, Sampler: nearestSampler(gpu3d.WrapRepeat)},
	}
	c, target := sampleCall(t, d, sampleTwoPixelHLSL, slots)

	// The states that drawSamplers returns are the states that Draw binds.
	fill()
	_, fs, err := d.drawSamplers(c)
	if err != nil {
		t.Fatalf("drawSamplers: %v", err)
	}
	for i, s := range fs {
		if cached, ok := d.samplers[samplerDesc3D(slots[i].Sampler)]; !ok || cached != s {
			t.Fatalf("slot %d gets a sampler state that the cache does not hold, so the cache released it", i)
		}
	}

	fill()
	mustDraw(t, d, c)
	if n := len(d.samplers); n != len(slots) {
		t.Errorf("the cache holds %d sampler states after the draw, want %d", n, len(slots))
	}
	// Pixel x reads texel x/8 - 2 before the wrap. The left half clamps, and the right half repeats.
	requireImage(t, "two samplers", readAll(t, target), func(x, y int) [4]byte {
		if x < 32 {
			return texelAt(p, max(x/8-2, 0), min(max(y/8-2, 0), sampleSide-1))
		}
		return texelAt(p, (x/8-2)%sampleSide, (y/8-2+sampleSide)%sampleSide)
	}, 0)
}

func TestDevice3DSampleErrors(t *testing.T) {
	d := newTestDevice3D(t)
	other := newTestDevice3D(t)
	tex := newSampled(t, d, gpu3d.FormatRGBA8, rgbaTexels())
	foreign := newSampled(t, other, gpu3d.FormatRGBA8, rgbaTexels())
	target := mustTexture(t, d, gpu3d.TextureDesc{Width: sampleSide, Height: sampleSide, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
	closed := mustTexture(t, d, gpu3d.TextureDesc{Width: sampleSide, Height: sampleSide, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	closed.Close()
	s := nearestSampler(gpu3d.WrapRepeat)
	tests := []struct {
		name string
		edit func(c *gpu3d.DrawCall)
		want string
	}{
		{"texture of another device", func(c *gpu3d.DrawCall) {
			c.FSTextures = []gpu3d.TextureBinding{{Texture: foreign, Sampler: s}}
		}, "DrawCall.FSTextures[0].Texture is not an open texture of this device"},
		{"closed texture", func(c *gpu3d.DrawCall) {
			c.FSTextures = []gpu3d.TextureBinding{{Texture: closed, Sampler: s}}
		}, "DrawCall.FSTextures[0].Texture is not an open texture of this device"},
		{"texture without UsageSampled", func(c *gpu3d.DrawCall) {
			c.VSTextures = []gpu3d.TextureBinding{{Texture: target, Sampler: s}}
		}, "DrawCall.VSTextures[0].Texture has no UsageSampled"},
		{"target as texture", func(c *gpu3d.DrawCall) {
			c.FSTextures = []gpu3d.TextureBinding{{Texture: c.Target, Sampler: s}}
		}, "DrawCall.FSTextures[0].Texture is DrawCall.Target"},
		{"bad sampler", func(c *gpu3d.DrawCall) {
			c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: gpu3d.SamplerDesc{WrapS: 9}}}
		}, "SamplerDesc.WrapS"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := sampleCall(t, d, samplePixelHLSL, nil)
			// The target of sampleCall samples, so a texture of the target is also a render target.
			targetTex := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8,
				Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
			c.Target = targetTex
			tc.edit(&c)
			err := d.Draw(c)
			if err == nil {
				t.Fatalf("Draw = nil, want an error with %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Draw = %q, want text %q", err, tc.want)
			}
		})
	}
}
