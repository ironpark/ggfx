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
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// newTestDevice3D returns a WARP device and closes it at the end of the test. Each Windows has WARP, so a
// host without it fails the test.
func newTestDevice3D(t *testing.T) *Device3D {
	t.Helper()

	d, err := NewDevice3D(Device3DOptions{WARP: true})
	if err != nil {
		t.Fatalf("WARP device: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// releaseCounts closes dev with closeDevice and reports how many references remain on the DXGI
// device and on its adapter. The function holds its own reference to each object and releases it
// last, so each Release returns the count of the other references. A leaked reference raises the
// count.
func releaseCounts(t *testing.T, dev *_ID3D11Device, closeDevice func()) (device uint32, adapter uint32) {
	t.Helper()

	dp, err := dev.QueryInterface(&_IID_IDXGIDevice)
	if err != nil {
		t.Fatal(err)
	}
	dxgiDevice := (*_IDXGIDevice)(dp)
	adapterObj, err := dxgiDevice.GetAdapter()
	if err != nil {
		dxgiDevice.Release()
		t.Fatal(err)
	}

	closeDevice()
	device = dxgiDevice.Release()
	adapter = adapterObj.Release()
	return device, adapter
}

func TestDevice3DWARP(t *testing.T) {
	d := newTestDevice3D(t)

	name := d.AdapterName()
	if name == "" {
		t.Fatal("AdapterName() is empty")
	}
	t.Logf("WARP adapter: %q", name)
	if !strings.Contains(name, "Microsoft Basic Render Driver") {
		t.Fatalf("AdapterName() = %q, want the name of the WARP adapter %q", name, "Microsoft Basic Render Driver")
	}
	if err := d.device.GetDeviceRemovedReason(); err != nil {
		t.Fatalf("GetDeviceRemovedReason() returned %v, want nil", err)
	}
}

// TestDevice3DContract tests the fixed answers of the device to the decoder: it compiles HLSL, it counts
// the memory estimate of gpu3d for each texture, and it needs no bounds check of the vertices.
func TestDevice3DContract(t *testing.T) {
	d := newTestDevice3D(t)

	if got := d.ShaderLanguage(); got != gpu3d.ShaderHLSL {
		t.Errorf("ShaderLanguage() = %d, want ShaderHLSL", got)
	}
	if d.RequiresVertexBoundsCheck() {
		t.Error("RequiresVertexBoundsCheck() is true, want false")
	}
	for _, desc := range []gpu3d.TextureDesc{
		{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled},
		{Width: 1, Height: 8192, Format: gpu3d.FormatR8, Usage: gpu3d.UsageSampled},
		{Width: 300, Height: 200, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil},
		{Width: 2048, Height: 2048, Format: gpu3d.FormatRGBA16F, Usage: gpu3d.UsageRenderTarget},
	} {
		if got, want := d.TextureMemoryBytes(desc), desc.MemoryBytes(); got != want {
			t.Errorf("TextureMemoryBytes(%+v) = %d, want %d", desc, got, want)
		}
	}
}

func TestDevice3DCloseTwice(t *testing.T) {
	d := newTestDevice3D(t)
	name := d.AdapterName()

	d.Close()
	if d.device != nil || d.context != nil {
		t.Fatal("Close did not clear the device and the context fields")
	}

	// The second Close must not release the device or the context again.
	d.Close()
	if got := d.AdapterName(); got != name {
		t.Fatalf("AdapterName() after Close = %q, want %q", got, name)
	}
}

func TestDevice3DTwo(t *testing.T) {
	first := newTestDevice3D(t)
	second, err := NewDevice3D(Device3DOptions{WARP: true})
	if err != nil {
		t.Fatalf("second device: %v", err)
	}
	// Cleanups run in reverse order, so the target is released before the device is closed.
	t.Cleanup(second.Close)

	first.Close()

	device, ctx := second.device, second.context
	target, view := newWrapperTarget(t, device)
	ctx.ClearRenderTargetView(view, &[4]float32{0.2, 0.4, 0.6, 1})
	expectWrapperPixels(t, "second device after the first is closed", readWrapperTexture(t, device, ctx, target), [4]byte{51, 102, 153, 255}, 1)
}

func TestDevice3DReleases(t *testing.T) {
	// Create and close 50 devices. Each creation must succeed.
	newTestDevice3D(t).Close()
	for i := 1; i < 50; i++ {
		d, err := NewDevice3D(Device3DOptions{WARP: true})
		if err != nil {
			t.Fatalf("device %d: %v", i, err)
		}
		d.Close()
	}

	// The control is a device that NewDevice3D does not create. Direct3D can keep internal
	// references, so the counts of NewDevice3D are compared with the counts of the control. When
	// Direct3D keeps no internal reference, both counts are 0.
	cd, _, cc, err := _D3D11CreateDevice(nil, _D3D_DRIVER_TYPE_WARP, 0, 0, []_D3D_FEATURE_LEVEL{_D3D_FEATURE_LEVEL_11_0}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	control := (*_ID3D11Device)(cd)
	controlCtx := (*_ID3D11DeviceContext)(cc)
	wantDevice, wantAdapter := releaseCounts(t, control, func() {
		controlCtx.ClearState()
		controlCtx.Flush()
		controlCtx.Release()
		control.Release()
	})

	d := newTestDevice3D(t)
	gotDevice, gotAdapter := releaseCounts(t, d.device, d.Close)
	if gotDevice != wantDevice {
		t.Errorf("DXGI device has %d references after Close, want %d", gotDevice, wantDevice)
	}
	if gotAdapter != wantAdapter {
		t.Errorf("adapter has %d references after Close, want %d", gotAdapter, wantAdapter)
	}
}

func TestDevice3DHardware(t *testing.T) {
	d, err := NewDevice3D(Device3DOptions{})
	if err != nil {
		t.Skipf("hardware device is not available: %v", err)
	}
	defer d.Close()

	t.Logf("hardware adapter: %q", d.AdapterName())
}

// TestDevice3DLost verifies that Lost reports no loss on a live WARP device and on a live hardware device,
// and no loss after Close. The hardware adapter has no safe removal, because a forced reset stops the GPU
// of the whole host. TestDevice3DLostAfterRemoval removes a WARP device.
func TestDevice3DLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Device3DOptions
	}{
		{"WARP", Device3DOptions{WARP: true}},
		{"hardware", Device3DOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openResourceDevice(t, tc.opts)
			if err := d.Lost(); err != nil {
				t.Fatalf("Lost() of a live %s device %q = %v, want nil", tc.name, d.AdapterName(), err)
			}
			d.Close()
			if err := d.Lost(); err != nil {
				t.Fatalf("Lost() after Close = %v, want nil", err)
			}
		})
	}
}

// TestDevice3DLostAfterRemoval removes a WARP device with the out-of-range update of removeWARPDevice.
// Lost must name the removal, and give the DXGI code in hex and by name. A removed device does not
// recover, so a second query gives the same text. Only WARP is removed on purpose.
func TestDevice3DLostAfterRemoval(t *testing.T) {
	d := openResourceDevice(t, Device3DOptions{WARP: true})
	removeWARPDevice(t, d)

	err := d.Lost()
	if err == nil {
		t.Fatal("Lost() of a removed WARP device = nil, want an error")
	}
	t.Logf("Lost() of a removed WARP device: %v", err)
	for _, want := range []string{"the device is removed", "0x887A0005", "DXGI_ERROR_DEVICE_REMOVED"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Lost() = %q, want the text %q", err, want)
		}
	}
	if again := d.Lost(); again == nil || again.Error() != err.Error() {
		t.Fatalf("second Lost() = %v, want %q", again, err)
	}
}
