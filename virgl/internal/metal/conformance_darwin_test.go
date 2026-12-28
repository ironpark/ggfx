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

package metal

import (
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/gpu3dtest"
)

// TestDeviceMetalConformance runs the shared gpu3d conformance suite on the Metal device so both
// Direct3D 11 and Metal uphold every contract that the decoder relies on.
func TestDeviceMetalConformance(t *testing.T) {
	gpu3dtest.RunAll(t, func(t *testing.T) gpu3d.Device {
		t.Helper()
		d, err := NewDeviceMetal()
		if err != nil {
			t.Fatalf("Metal device: %v", err)
		}
		return d
	})
}
