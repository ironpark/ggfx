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

//go:build !windows

package virgl

import (
	"errors"
	"fmt"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// errNeedsWindows is the error of each call that needs Direct3D 11.
var errNeedsWindows = fmt.Errorf("Direct3D 11 needs Windows: %w", errors.ErrUnsupported)

// openDevice reports that this system has no Direct3D 11.
func openDevice(DeviceOptions) (gpu3d.Device, error) {
	return nil, errNeedsWindows
}

// compileStage reports that this system has no HLSL compiler.
func compileStage(_, _, _ string) ([]byte, error) {
	return nil, errNeedsWindows
}
