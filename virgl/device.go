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

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// MaxCompileTextBytes is the largest shader text of one stage, 256 KiB. A device refuses a pipeline with a
// longer text before a compile, so the option Compile never gets one.
const MaxCompileTextBytes = gpu3d.MaxShaderBytes

// ErrCompilerUnavailable marks a failure of the shader compiler, not of the shader text. A compiler
// process that did not start is an example. An error of the option Compile that wraps it is not
// recorded, so the next pipeline with the same text compiles again. The error of Submit (and of
// CreateResource for a depth texture) wraps it, so errors.Is finds it.
//
// The device records the text of each other error of a pipeline compile. A later pipeline with the same
// HLSL text gets a new error with the start of that text, and it wraps no error of the option Compile. The
// record holds a limited number of texts, so a text that was not used for a long time compiles again. The
// device records no failure of its built-in draws.
var ErrCompilerUnavailable = gpu3d.ErrCompilerUnavailable

// DeviceOptions are the options of NewDeviceDecoder.
type DeviceOptions struct {
	// WARP selects the software adapter of Windows. The default is the hardware adapter. The option is for
	// Windows only: with WARP set, NewDeviceDecoder gives an error on macOS and on Linux that wraps
	// errors.ErrUnsupported. macOS has no software adapter. On Linux the default is a hardware GPU too, and
	// only the variable GGFX_VIRGL_VULKAN=cpu of the environment selects the software device of a Vulkan
	// driver: a host without a GPU gives an error and no software device. The package comment has the
	// reason.
	WARP bool

	// MaxDecoders is the limit on the open decoders of the family, the root included.
	// The value 0 selects the default of 64. A negative value gives an error.
	MaxDecoders int

	// Compile compiles the HLSL text src of one stage and returns the bytecode of the entry point for
	// the target profile, as CompileStage does. The device calls it on the goroutine of the family. It
	// calls it for each stage of a pipeline and of a built-in draw that is not in its bytecode cache. Nil
	// selects CompileStage in the calling process. An error that wraps ErrCompilerUnavailable is not
	// recorded.
	//
	// The option is for Windows only. The Metal device of macOS has no HLSL: Metal compiles MSL in a
	// service of the system. The Vulkan device of Linux has none either: the Vulkan driver compiles
	// SPIR-V in the process of the decoder. With a Compile function, NewDeviceDecoder gives an error on
	// both systems that wraps errors.ErrUnsupported. The package comment has the confinement of a decoder
	// on macOS and on Linux.
	Compile func(src, entry, target string) ([]byte, error)
}

// NewDeviceDecoder opens the GPU device of the system and returns the root decoder of a new family on it,
// with the name of the adapter. The device is Direct3D 11 on Windows, Metal on macOS (macOS 14 and
// later), and Vulkan 1.3 on 64-bit Linux (linux/amd64 and linux/arm64). The decoder owns the device. The
// last Close of the family closes the device after the resources. On each other system, the error wraps
// errors.ErrUnsupported. On macOS and on Linux, the options WARP and Compile give such an error too, and
// the package comment lists the limits of the Metal device and of the Vulkan device. On Linux, the error
// also wraps errors.ErrUnsupported on a host without the Vulkan loader, or without a driver that has
// Vulkan 1.3 and each part of it that the device uses. The default adapter there is a hardware GPU, and
// only the variable GGFX_VIRGL_VULKAN=cpu of the environment selects the software device.
//
// Call NewDeviceDecoder on the goroutine that serves the family, after runtime.LockOSThread. See the
// concurrency rule of Decoder.
func NewDeviceDecoder(o DeviceOptions) (*Decoder, string, error) {
	limit, err := familyLimit(o.MaxDecoders)
	if err != nil {
		return nil, "", err
	}
	dev, err := openDevice(o)
	if err != nil {
		return nil, "", fmt.Errorf("virgl: new device: %w", err)
	}
	return newRoot(dev, dev.Close, limit), dev.AdapterName(), nil
}

// CompileStage compiles the HLSL text src of one stage in the calling process, as a device without the
// option Compile does. It returns the bytecode of the entry point for the target profile. A compiler process
// calls it for each request of a device with the option Compile. HLSL is the language of the Direct3D 11
// device only. On a system other than Windows, macOS and Linux included, the error wraps
// errors.ErrUnsupported.
func CompileStage(src, entry, target string) ([]byte, error) {
	return compileStage(src, entry, target)
}
