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

package vulkan

import (
	"errors"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/gpu3dtest"
)

// newTestDevice opens a DeviceVulkan for a test. It uses the validation layer as the other tests of
// the package do, see validationWanted, and it skips the test on a machine without a device that the
// package can use. The cleanup of the test closes the device and then fails the test for each error
// of the validation layer, also for an object that the device did not destroy.
func newTestDevice(t *testing.T) *DeviceVulkan {
	t.Helper()
	validate := validationWanted(t, testLibrary(t))
	d, err := NewDeviceVulkan(DeviceVulkanOptions{Validation: validate})
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			unavailable(t, "%v", err)
		}
		t.Fatalf("Vulkan device: %v", err)
	}
	// The cleanups of a test run in the reverse order, so this one runs after the cleanup of each
	// resource that the test creates later.
	t.Cleanup(func() {
		assertNoValidationErrors(t, d.inst)
		d.Close()
		assertNoValidationErrors(t, d.inst)
	})
	return d
}

// TestDeviceVulkanConformance runs the shared gpu3d conformance suite on the Vulkan device, so
// Direct3D 11, Metal, and Vulkan uphold every contract that the decoder relies on. The validation layer
// reports no error for a command of the suite.
func TestDeviceVulkanConformance(t *testing.T) {
	gpu3dtest.RunAll(t, func(t *testing.T) gpu3d.Device {
		t.Helper()
		return newTestDevice(t)
	})
}
