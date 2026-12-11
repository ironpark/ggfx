// Copyright 2026 The Ebiten Authors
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

//go:build !js

package render

import (
	"errors"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// forceSingleThread reports whether the graphics commands always run on the goroutine that
// flushes them, whatever Options.SingleThread says. Outside the browser, Init can start a render
// thread.
const forceSingleThread = false

// newGraphicsDriverForSurface is not called outside the browser, where Init creates the driver.
func newGraphicsDriverForSurface(desc graphicsdriver.SurfaceDescriptor, o *Options) (graphicsdriver.Graphics, error) {
	return nil, errors.New("render: Init created no graphics driver")
}
