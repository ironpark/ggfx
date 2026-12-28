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
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// testDeviceOptions are the options of the device that each Mac has: the default Metal device. macOS has no
// software adapter, so the tests run on the GPU of the host.
var testDeviceOptions = DeviceOptions{}

// openTestDevice opens the default Metal device, which the caller closes. It takes the path of
// NewDeviceDecoder, so the tests run the device that a caller of this package gets.
func openTestDevice() (gpu3d.Device, error) {
	return openDevice(testDeviceOptions)
}

// newGPUDevice returns a Metal device that the test closes. A Mac without a Metal device fails the test: a
// skip here hides that no GPU test ran.
func newGPUDevice(t *testing.T) gpu3d.Device {
	t.Helper()
	d, err := openTestDevice()
	if err != nil {
		t.Fatalf("Metal device: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// forEachGPUDevice runs fn on the Metal device in the subtest Metal.
func forEachGPUDevice(t *testing.T, fn func(t *testing.T, d gpu3d.Device)) {
	t.Helper()
	t.Run("Metal", func(t *testing.T) { fn(t, newGPUDevice(t)) })
}
