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
	"errors"
	"fmt"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/metal"
)

// openDevice opens the default Metal device of the system. macOS has no software adapter that the
// option WARP could select, and the Metal device compiles its shaders itself, so it has no use for the
// option Compile. A device that ignored one of them would draw on another GPU, or compile in another
// process, than the caller asked for. So each of the two options is an error that wraps
// errors.ErrUnsupported.
func openDevice(o DeviceOptions) (gpu3d.Device, error) {
	if o.WARP {
		return nil, fmt.Errorf("WARP is not supported on macOS: %w", errors.ErrUnsupported)
	}
	if o.Compile != nil {
		return nil, fmt.Errorf("DeviceOptions.Compile is not supported on macOS: %w", errors.ErrUnsupported)
	}
	dev, err := metal.NewDeviceMetal()
	if err != nil {
		return nil, err
	}
	return dev, nil
}
