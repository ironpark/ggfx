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
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// testDeviceOptions are the options of the device that each Windows has: the software adapter WARP.
var testDeviceOptions = DeviceOptions{WARP: true}

// openTestDevice opens a WARP device, which the caller closes.
func openTestDevice() (gpu3d.Device, error) {
	return d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: true})
}

// newGPUDevice returns a WARP device that the test closes.
func newGPUDevice(t *testing.T) gpu3d.Device {
	t.Helper()
	d, err := openTestDevice()
	if err != nil {
		t.Fatalf("WARP device: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// forEachGPUDevice runs fn on a WARP device, and on the hardware device when it exists. Each Windows has
// WARP, so a host without it fails the test. A host without a GPU skips only the hardware subtest.
func forEachGPUDevice(t *testing.T, fn func(t *testing.T, d gpu3d.Device)) {
	t.Helper()
	t.Run("WARP", func(t *testing.T) { fn(t, newGPUDevice(t)) })
	t.Run("hardware", func(t *testing.T) {
		d, err := d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: false})
		if err != nil {
			t.Skipf("no hardware device: %v", err)
		}
		t.Cleanup(d.Close)
		fn(t, d)
	})
}

// TestNewDeviceDecoderHardware verifies that the default options select an adapter other than WARP. On a
// computer without a GPU, Windows gives the software adapter for these options too. The word warp in the list
// GGFX_DIRECTX marks such a computer, as in the tests of ggfx.
func TestNewDeviceDecoderHardware(t *testing.T) {
	for word := range strings.SplitSeq(os.Getenv("GGFX_DIRECTX"), ",") {
		if strings.TrimSpace(word) == "warp" {
			t.Skip("GGFX_DIRECTX has the word warp: this computer has no GPU")
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, name, err := NewDeviceDecoder(DeviceOptions{})
	if err != nil {
		t.Skipf("no hardware device: %v", err)
	}
	t.Cleanup(dec.Close)
	if warp := newGPUDevice(t); name == warp.AdapterName() {
		t.Fatalf("the default options selected the WARP adapter %q", name)
	}
}
