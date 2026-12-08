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
	"testing"
	"unsafe"
)

// wrapperTargetSize is the width and height of the test textures in pixels.
const wrapperTargetSize = 4

// wrapperVertexShader passes the 2D position of each vertex to the clip space.
const wrapperVertexShader = `
struct VSInput {
	float2 pos : POSITION;
};

struct VSOutput {
	float4 pos : SV_POSITION;
};

VSOutput main(VSInput input) {
	VSOutput output;
	output.pos = float4(input.pos, 0.0, 1.0);
	return output;
}
`

// wrapperPixelShader writes red to every pixel.
const wrapperPixelShader = `
float4 main() : SV_Target {
	return float4(1.0, 0.0, 0.0, 1.0);
}
`

// newWARPDevice creates a WARP device and its immediate context. The test skips when the device
// cannot be created.
func newWARPDevice(t *testing.T) (*_ID3D11Device, *_ID3D11DeviceContext) {
	t.Helper()

	// Use the feature level of graphics11, so the test device matches the production device.
	d, _, c, err := _D3D11CreateDevice(nil, _D3D_DRIVER_TYPE_WARP, 0, 0, []_D3D_FEATURE_LEVEL{_D3D_FEATURE_LEVEL_11_0}, true, true)
	if err != nil {
		t.Skipf("WARP device is not available: %v", err)
	}
	device := (*_ID3D11Device)(d)
	ctx := (*_ID3D11DeviceContext)(c)
	t.Cleanup(func() {
		ctx.Release()
		device.Release()
	})
	return device, ctx
}

// newWrapperTarget creates a 4 x 4 R8G8B8A8_UNORM render target and its render target view.
func newWrapperTarget(t *testing.T, device *_ID3D11Device) (*_ID3D11Texture2D, *_ID3D11RenderTargetView) {
	t.Helper()

	tex, err := device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:      wrapperTargetSize,
		Height:     wrapperTargetSize,
		MipLevels:  1,
		ArraySize:  1,
		Format:     _DXGI_FORMAT_R8G8B8A8_UNORM,
		SampleDesc: _DXGI_SAMPLE_DESC{Count: 1},
		Usage:      _D3D11_USAGE_DEFAULT,
		BindFlags:  uint32(_D3D11_BIND_RENDER_TARGET),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tex.Release()
	})

	view, err := device.CreateRenderTargetView(unsafe.Pointer(tex), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		view.Release()
	})
	return tex, view
}

// readWrapperTexture copies a 4 x 4 R8G8B8A8_UNORM texture to a staging texture and returns its
// 64 bytes in row order.
func readWrapperTexture(t *testing.T, device *_ID3D11Device, ctx *_ID3D11DeviceContext, src *_ID3D11Texture2D) []byte {
	t.Helper()

	staging, err := device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:          wrapperTargetSize,
		Height:         wrapperTargetSize,
		MipLevels:      1,
		ArraySize:      1,
		Format:         _DXGI_FORMAT_R8G8B8A8_UNORM,
		SampleDesc:     _DXGI_SAMPLE_DESC{Count: 1},
		Usage:          _D3D11_USAGE_STAGING,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Release()

	ctx.CopyResource(unsafe.Pointer(staging), unsafe.Pointer(src))

	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := ctx.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		t.Fatal(err)
	}
	defer ctx.Unmap(unsafe.Pointer(staging), 0)

	rowPitch := int(mapped.RowPitch)
	if mapped.pData == nil || rowPitch < 4*wrapperTargetSize {
		t.Fatalf("mapped staging texture has RowPitch %d, want at least %d", rowPitch, 4*wrapperTargetSize)
	}
	rows := unsafe.Slice((*byte)(mapped.pData), rowPitch*wrapperTargetSize)
	pixels := make([]byte, 0, 4*wrapperTargetSize*wrapperTargetSize)
	for y := 0; y < wrapperTargetSize; y++ {
		pixels = append(pixels, rows[y*rowPitch:y*rowPitch+4*wrapperTargetSize]...)
	}
	return pixels
}

// expectWrapperPixels fails the test when one channel of a pixel differs from want by more than
// tolerance.
func expectWrapperPixels(t *testing.T, name string, got []byte, want [4]byte, tolerance int) {
	t.Helper()

	const size = 4 * wrapperTargetSize * wrapperTargetSize
	if len(got) != size {
		t.Fatalf("%s: got %d bytes, want %d", name, len(got), size)
	}
	for i := 0; i < len(got); i += 4 {
		for c := 0; c < 4; c++ {
			d := int(got[i+c]) - int(want[c])
			if d < -tolerance || d > tolerance {
				t.Fatalf("%s: pixel %d channel %d is %d, want %d with tolerance %d", name, i/4, c, got[i+c], want[c], tolerance)
			}
		}
	}
}

// compileWrapperShader compiles the HLSL source with the compile function of the package.
func compileWrapperShader(t *testing.T, src string, target string) *_ID3DBlob {
	t.Helper()

	blob, err := _D3DCompile([]byte(src), "wrapper_test", nil, nil, "main", target, shaderCompileFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		blob.Release()
	})
	return blob
}

func TestD3D11WrappersClearAndCopy(t *testing.T) {
	device, ctx := newWARPDevice(t)
	a, aView := newWrapperTarget(t, device)
	b, bView := newWrapperTarget(t, device)

	ctx.ClearRenderTargetView(aView, &[4]float32{0.2, 0.4, 0.6, 1})
	expectWrapperPixels(t, "clear to (0.2, 0.4, 0.6, 1)", readWrapperTexture(t, device, ctx, a), [4]byte{51, 102, 153, 255}, 1)

	ctx.ClearRenderTargetView(aView, &[4]float32{1, 0, 0, 0.5})
	expectWrapperPixels(t, "clear to (1, 0, 0, 0.5)", readWrapperTexture(t, device, ctx, a), [4]byte{255, 0, 0, 128}, 1)

	// CopyResource(dst, src) must copy A into B. The swapped order leaves B green.
	ctx.ClearRenderTargetView(aView, &[4]float32{1, 0, 0, 1})
	ctx.ClearRenderTargetView(bView, &[4]float32{0, 1, 0, 1})
	ctx.CopyResource(unsafe.Pointer(b), unsafe.Pointer(a))
	expectWrapperPixels(t, "CopyResource destination", readWrapperTexture(t, device, ctx, b), [4]byte{255, 0, 0, 255}, 1)
	expectWrapperPixels(t, "CopyResource source", readWrapperTexture(t, device, ctx, a), [4]byte{255, 0, 0, 255}, 1)
}

func TestD3D11WrappersDeviceRemovedReason(t *testing.T) {
	device, ctx := newWARPDevice(t)
	if err := device.GetDeviceRemovedReason(); err != nil {
		t.Fatalf("fresh device: GetDeviceRemovedReason() returned %v, want nil", err)
	}

	_, view := newWrapperTarget(t, device)
	ctx.ClearRenderTargetView(view, &[4]float32{0.2, 0.4, 0.6, 1})
	if err := device.GetDeviceRemovedReason(); err != nil {
		t.Fatalf("after clear: GetDeviceRemovedReason() returned %v, want nil", err)
	}
}

// TestRemovedReasonText verifies the text of each DXGI removal code: the code in hex and its name from
// the DXGI_ERROR page of Microsoft. Another code gives the hex only.
func TestRemovedReasonText(t *testing.T) {
	for _, tc := range []struct {
		code removedReason
		want string
	}{
		{0x887A0006, "0x887A0006 DXGI_ERROR_DEVICE_HUNG"},
		{0x887A0005, "0x887A0005 DXGI_ERROR_DEVICE_REMOVED"},
		{0x887A0007, "0x887A0007 DXGI_ERROR_DEVICE_RESET"},
		{0x887A0020, "0x887A0020 DXGI_ERROR_DRIVER_INTERNAL_ERROR"},
		{0x887A0001, "0x887A0001 DXGI_ERROR_INVALID_CALL"},
		{0x8007000E, "0x8007000E"},
	} {
		if got := tc.code.Error(); got != tc.want {
			t.Errorf("removedReason(%d).Error() = %q, want %q", uint32(tc.code), got, tc.want)
		}
	}
}

func TestD3D11WrappersDraw(t *testing.T) {
	device, ctx := newWARPDevice(t)
	target, view := newWrapperTarget(t, device)

	vsBlob := compileWrapperShader(t, wrapperVertexShader, "vs_4_0")
	vs, err := device.CreateVertexShader(vsBlob.GetBufferPointer(), vsBlob.GetBufferSize(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		vs.Release()
	})

	psBlob := compileWrapperShader(t, wrapperPixelShader, "ps_4_0")
	ps, err := device.CreatePixelShader(psBlob.GetBufferPointer(), psBlob.GetBufferSize(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ps.Release()
	})

	semantic := []byte("POSITION\x00")
	layout, err := device.CreateInputLayout([]_D3D11_INPUT_ELEMENT_DESC{
		{
			SemanticName:   &semantic[0],
			Format:         _DXGI_FORMAT_R32G32_FLOAT,
			InputSlotClass: _D3D11_INPUT_PER_VERTEX_DATA,
		},
	}, vsBlob.GetBufferPointer(), vsBlob.GetBufferSize())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		layout.Release()
	})

	// The first three positions cover the whole target. The next three positions are degenerate,
	// so they draw nothing.
	vertices := []float32{
		-1, -1,
		3, -1,
		-1, 3,
		0, 0,
		0, 0,
		0, 0,
	}
	vb, err := device.CreateBuffer(&_D3D11_BUFFER_DESC{
		ByteWidth: uint32(4 * len(vertices)),
		Usage:     _D3D11_USAGE_IMMUTABLE,
		BindFlags: uint32(_D3D11_BIND_VERTEX_BUFFER),
	}, &_D3D11_SUBRESOURCE_DATA{pSysMem: unsafe.Pointer(&vertices[0])})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		vb.Release()
	})

	rs, err := device.CreateRasterizerState(&_D3D11_RASTERIZER_DESC{
		FillMode:        _D3D11_FILL_SOLID,
		CullMode:        _D3D11_CULL_NONE,
		DepthClipEnable: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rs.Release()
	})

	ctx.IASetInputLayout(layout)
	ctx.IASetVertexBuffers(0, []*_ID3D11Buffer{vb}, []uint32{8}, []uint32{0})
	ctx.IASetPrimitiveTopology(_D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST)
	ctx.VSSetShader(vs, nil)
	ctx.PSSetShader(ps, nil)
	ctx.RSSetState(rs)
	ctx.RSSetViewports([]_D3D11_VIEWPORT{{
		Width:    wrapperTargetSize,
		Height:   wrapperTargetSize,
		MinDepth: 0,
		MaxDepth: 1,
	}})
	ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{view}, nil)

	clearColor := [4]float32{0.2, 0.4, 0.6, 1}
	clearPixel := [4]byte{51, 102, 153, 255}
	drawPixel := [4]byte{255, 0, 0, 255}

	ctx.ClearRenderTargetView(view, &clearColor)
	ctx.Draw(3, 0)
	expectWrapperPixels(t, "Draw(3, 0)", readWrapperTexture(t, device, ctx, target), drawPixel, 1)

	ctx.ClearRenderTargetView(view, &clearColor)
	ctx.Draw(0, 0)
	expectWrapperPixels(t, "Draw(0, 0)", readWrapperTexture(t, device, ctx, target), clearPixel, 1)

	// Draw(3, 3) reads the degenerate vertices 3, 4, and 5. A dropped StartVertexLocation draws
	// the covering vertices instead.
	ctx.ClearRenderTargetView(view, &clearColor)
	ctx.Draw(3, 3)
	expectWrapperPixels(t, "Draw(3, 3)", readWrapperTexture(t, device, ctx, target), clearPixel, 1)
}
