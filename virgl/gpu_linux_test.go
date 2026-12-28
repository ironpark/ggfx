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
	"os"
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
//
// With GGFX_VIRGL_VULKAN_VALIDATION=1 the device runs the validation layer of Vulkan, and the test fails
// for each error that the layer reports up to the end of the Close of the device, see closeChecked. The
// layer does not stop a command that breaks a rule, and such a command can draw the right texels.
func newGPUDevice(t *testing.T) gpu3d.Device {
	t.Helper()
	d, err := openTestDevice()
	if err != nil {
		t.Fatalf("Vulkan device: %v", err)
	}
	closeChecked(t, d)
	return d
}

// forEachGPUDevice runs fn on the Vulkan device in the subtest Vulkan.
func forEachGPUDevice(t *testing.T, fn func(t *testing.T, d gpu3d.Device)) {
	t.Helper()
	t.Run("Vulkan", func(t *testing.T) { fn(t, newGPUDevice(t)) })
}

// TestGPUDeviceValidation checks that the device of the GPU tests gives the errors of the validation layer
// to checkValidation: it has the methods, it runs the layer exactly when the environment asks for it, and
// a new device has no error. internal/vulkan tests that an error of the layer reaches ValidationErrors,
// before and after Close.
func TestGPUDeviceValidation(t *testing.T) {
	d := newGPUDevice(t)
	v, ok := d.(validatedDevice)
	if !ok {
		t.Fatalf("the device %T has no method of the validation layer", d)
	}
	if want := os.Getenv("GGFX_VIRGL_VULKAN_VALIDATION") == "1"; v.ValidationEnabled() != want {
		t.Errorf("ValidationEnabled = %t, want %t", v.ValidationEnabled(), want)
	}
	if errs := v.ValidationErrors(); len(errs) != 0 {
		t.Errorf("a new device has the validation errors %q", errs)
	}
}
