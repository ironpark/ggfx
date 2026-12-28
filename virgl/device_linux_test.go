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
	"os"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestDeviceLinux opens the Vulkan device of the machine through the decoder. A machine without a
// Vulkan loader or without a device that the package can use skips the test, unless the environment
// variable GGFX_VIRGL_VULKAN_REQUIRE is "1".
func TestDeviceLinux(t *testing.T) {
	dec, name, err := NewDeviceDecoder(DeviceOptions{})
	if err != nil {
		if dec != nil || name != "" {
			t.Errorf("NewDeviceDecoder: decoder %v, name %q with the error %v", dec, name, err)
		}
		if errors.Is(err, errors.ErrUnsupported) && os.Getenv("GGFX_VIRGL_VULKAN_REQUIRE") != "1" {
			t.Skipf("no Vulkan device: %v", err)
		}
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	closeDecoderChecked(t, dec)
	if name == "" {
		t.Error("NewDeviceDecoder returned an empty adapter name")
	}
	t.Logf("adapter %q", name)
	if err := dec.DeviceLost(); err != nil {
		t.Errorf("DeviceLost of a new decoder: %v", err)
	}
}

// TestDeviceLinuxSPIRV checks what the decoder reads of the Vulkan device: it takes SPIR-V modules, and
// the caller keeps each vertex inside its buffer.
func TestDeviceLinuxSPIRV(t *testing.T) {
	dev, err := openDevice(DeviceOptions{})
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) && os.Getenv("GGFX_VIRGL_VULKAN_REQUIRE") != "1" {
			t.Skipf("no Vulkan device: %v", err)
		}
		t.Fatalf("openDevice: %v", err)
	}
	closeChecked(t, dev)
	if dev.ShaderLanguage() != gpu3d.ShaderSPIRV {
		t.Errorf("ShaderLanguage = %d, want gpu3d.ShaderSPIRV", dev.ShaderLanguage())
	}
	if !dev.RequiresVertexBoundsCheck() {
		t.Error("RequiresVertexBoundsCheck = false, want true")
	}
	if dev.AdapterName() == "" {
		t.Error("AdapterName is empty")
	}
	if err := dev.Lost(); err != nil {
		t.Errorf("Lost of a new device: %v", err)
	}
}

// TestDeviceLinuxRefusesOptions checks that the options of Direct3D 11 are errors on Linux and not
// ignored: WARP would draw on another adapter than the caller asked for, and Compile would never run.
func TestDeviceLinuxRefusesOptions(t *testing.T) {
	compile := func(_, _, _ string) ([]byte, error) {
		t.Error("the device called DeviceOptions.Compile")
		return nil, nil
	}
	for _, c := range []struct {
		name string
		opts DeviceOptions
	}{
		{"WARP", DeviceOptions{WARP: true}},
		{"Compile", DeviceOptions{Compile: compile}},
		{"WARP and Compile", DeviceOptions{WARP: true, Compile: compile}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dec, name, err := NewDeviceDecoder(c.opts)
			if dec != nil {
				dec.Close()
			}
			if dec != nil || name != "" || !errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("NewDeviceDecoder: decoder %v, name %q, error %v, want only an error that wraps errors.ErrUnsupported", dec, name, err)
			}
		})
	}
}

// TestCompileStageLinux checks that CompileStage, which compiles HLSL for Direct3D 11, is not supported
// on Linux.
func TestCompileStageLinux(t *testing.T) {
	code, err := CompileStage("float4 main() : SV_Target { return float4(1, 0, 0, 1); }", "main", "ps_5_0")
	if code != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("CompileStage: %d bytes, error %v, want only an error that wraps errors.ErrUnsupported", len(code), err)
	}
}
