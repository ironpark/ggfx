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
	"fmt"

	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
)

// DeviceOptions are the options of NewDeviceDecoder.
type DeviceOptions struct {
	// WARP selects the software adapter of Windows. The default is the hardware adapter.
	WARP bool

	// MaxDecoders is the limit on the open decoders of the family, the root included.
	// The value 0 selects the default of 64. A negative value gives an error.
	MaxDecoders int
}

// NewDeviceDecoder opens a Direct3D 11 device and returns the root decoder of a new family on it,
// with the name of the adapter. The decoder owns the device. The last Close of the family closes the
// device after the resources.
//
// Call NewDeviceDecoder on the goroutine that serves the family, after runtime.LockOSThread. See the
// concurrency rule of Decoder.
func NewDeviceDecoder(o DeviceOptions) (*Decoder, string, error) {
	limit, err := familyLimit(o.MaxDecoders)
	if err != nil {
		return nil, "", err
	}
	dev, err := directx.NewDevice3D(directx.Device3DOptions{WARP: o.WARP})
	if err != nil {
		return nil, "", fmt.Errorf("virgl: new device: %w", err)
	}
	return newRoot(dev, dev.Close, limit), dev.AdapterName(), nil
}
