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
	"strings"
	"testing"
)

// newTestDevice3D returns a WARP device. The test skips when the device cannot be created.
func newTestDevice3D(t *testing.T) *Device3D {
	t.Helper()

	d, err := NewDevice3D(Device3DOptions{WARP: true})
	if err != nil {
		t.Skipf("WARP device is not available: %v", err)
	}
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
	defer d.Close()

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
	t.Cleanup(first.Close)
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

func TestDevice3DIgnoresEnv(t *testing.T) {
	warp := newTestDevice3D(t)
	defer warp.Close()

	t.Setenv("GGFX_DIRECTX", "warp")
	hardware, err := NewDevice3D(Device3DOptions{})
	if err != nil {
		t.Skipf("hardware device is not available: %v", err)
	}
	defer hardware.Close()

	if hardware.AdapterName() == warp.AdapterName() {
		t.Fatalf("hardware device has the WARP adapter %q; GGFX_DIRECTX must not select the adapter", warp.AdapterName())
	}
}
