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
	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// openDevice opens the Direct3D 11 device of the options.
func openDevice(o DeviceOptions) (gpu3d.Device, error) {
	dev, err := d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: o.WARP, Compile: o.Compile})
	if err != nil {
		return nil, err
	}
	return dev, nil
}

// compileStage runs D3DCompile in the calling process.
func compileStage(src, entry, target string) ([]byte, error) {
	return d3d11.CompileStage(src, entry, target)
}
