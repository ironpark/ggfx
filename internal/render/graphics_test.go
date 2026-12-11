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

package render

import (
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// TestOverrideDriverImplementation checks the implementation a driver given to SetDriver is
// reported as: the remote driver's is "remote", as docs/renderer-split.md promises, and any other
// is "go".
func TestOverrideDriverImplementation(t *testing.T) {
	prevImpl := DriverImplementation()
	prev := overrideDriver
	t.Cleanup(func() {
		overrideDriver = prev
		driverImpl.Store(prevImpl)
	})

	// A non-nil driver that is never called: newGraphicsDriver only returns it.
	var g struct{ graphicsdriver.Graphics }
	for _, tc := range []struct {
		lib  GraphicsLibrary
		want string
	}{
		{GraphicsLibraryRemote, "remote"},
		{GraphicsLibraryAuto, "go"},
		{GraphicsLibraryOpenGL, "go"},
	} {
		overrideDriver.g, overrideDriver.lib = g, tc.lib
		got, lib, err := newGraphicsDriver(GraphicsLibraryAuto, &Options{})
		if err != nil {
			t.Fatalf("newGraphicsDriver with a %v override: %v", tc.lib, err)
		}
		if got != graphicsdriver.Graphics(g) || lib != tc.lib {
			t.Fatalf("newGraphicsDriver with a %v override = (%v, %v), want the override", tc.lib, got, lib)
		}
		if impl := DriverImplementation(); impl != tc.want {
			t.Errorf("DriverImplementation() with a %v override = %q, want %q", tc.lib, impl, tc.want)
		}
	}
}
