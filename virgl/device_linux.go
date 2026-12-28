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
	"errors"
	"fmt"
	"os"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/vulkan"
)

// openDevice opens a Vulkan 1.3 device of the system: the best one that runs on a GPU, or one that runs
// on the CPU, such as lavapipe, when the environment variable GGFX_VIRGL_VULKAN is "cpu". The
// environment variable GGFX_VIRGL_VULKAN_VALIDATION=1 enables the validation layer of Vulkan with its
// synchronization validation.
//
// WARP is the software adapter of Direct3D, and the Vulkan device takes SPIR-V modules, so it has no
// use for the option Compile. A device that ignored one of them would draw on another adapter, or
// compile in another process, than the caller asked for. So each of the two options is an error that
// wraps errors.ErrUnsupported.
func openDevice(o DeviceOptions) (gpu3d.Device, error) {
	if o.WARP {
		return nil, fmt.Errorf("WARP is not supported on Linux: %w", errors.ErrUnsupported)
	}
	if o.Compile != nil {
		return nil, fmt.Errorf("DeviceOptions.Compile is not supported on Linux: %w", errors.ErrUnsupported)
	}
	dev, err := vulkan.NewDeviceVulkan(vulkan.DeviceVulkanOptions{
		Software:   os.Getenv("GGFX_VIRGL_VULKAN") == "cpu",
		Validation: os.Getenv("GGFX_VIRGL_VULKAN_VALIDATION") == "1",
	})
	if err != nil {
		return nil, err
	}
	return dev, nil
}
