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

//go:build !windows && !darwin && !(linux && (amd64 || arm64))

package virgl

import (
	"errors"
	"testing"
)

// TestDeviceNeedsWindows verifies that a program for another system builds with the device API, and that
// each call gives an error that wraps errors.ErrUnsupported.
func TestDeviceNeedsWindows(t *testing.T) {
	dec, name, err := NewDeviceDecoder(DeviceOptions{WARP: true})
	if dec != nil || name != "" || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("NewDeviceDecoder: decoder %v, name %q, error %v, want only an error that wraps errors.ErrUnsupported", dec, name, err)
	}
	code, err := CompileStage("float4 main() : SV_Target { return float4(1, 0, 0, 1); }", "main", "ps_5_0")
	if code != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("CompileStage: %d bytes, error %v, want only an error that wraps errors.ErrUnsupported", len(code), err)
	}
}
