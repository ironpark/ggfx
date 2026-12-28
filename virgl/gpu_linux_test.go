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

//go:build linux && (amd64 || arm64)

package virgl

import (
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// testDeviceOptions are the options of the device of the tests: the default Vulkan device. The option WARP
// is an error on Linux, so the environment selects the device and not the options. The default is the GPU
// of the host. A host without a GPU, as a runner of the continuous integration, sets GGFX_VIRGL_VULKAN=cpu,
// which selects the software device of the Vulkan driver lavapipe.
var testDeviceOptions = DeviceOptions{}

// openTestDevice opens the default Vulkan device, which the caller closes. It takes the path of
// NewDeviceDecoder, so the tests run the device that a caller of this package gets.
func openTestDevice() (gpu3d.Device, error) {
	return openDevice(testDeviceOptions)
}

// newGPUDevice returns a Vulkan device that the test closes. A host without a Vulkan device fails the test:
// a skip here hides that no GPU test ran. The device does not go to the software device by itself, so a
// host without a GPU fails too, until GGFX_VIRGL_VULKAN=cpu selects that device.
func newGPUDevice(t *testing.T) gpu3d.Device {
	t.Helper()
	d, err := openTestDevice()
	if err != nil {
		t.Fatalf("Vulkan device: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// forEachGPUDevice runs fn on the Vulkan device in the subtest Vulkan.
func forEachGPUDevice(t *testing.T, fn func(t *testing.T, d gpu3d.Device)) {
	t.Helper()
	t.Run("Vulkan", func(t *testing.T) { fn(t, newGPUDevice(t)) })
}
