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
	"image"
	"runtime"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestDeviceDarwin opens the Metal device of the machine. A Mac that runs the test has one, so a
// failure to open it fails the test.
func TestDeviceDarwin(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, name, err := NewDeviceDecoder(DeviceOptions{})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	defer dec.Close()
	if name == "" {
		t.Error("NewDeviceDecoder returned an empty adapter name")
	}
	t.Logf("adapter %q", name)
	if err := dec.DeviceLost(); err != nil {
		t.Errorf("DeviceLost of a new decoder: %v", err)
	}
}

// TestDeviceDarwinRefusesOptions checks that the options of Direct3D 11 are errors on macOS and not
// ignored: WARP would draw on the hardware GPU, and Compile would never run.
func TestDeviceDarwinRefusesOptions(t *testing.T) {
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

// TestCompileStageDarwin checks that CompileStage, which compiles HLSL for Direct3D 11, is not
// supported on macOS.
func TestCompileStageDarwin(t *testing.T) {
	code, err := CompileStage("float4 main() : SV_Target { return float4(1, 0, 0, 1); }", "main", "ps_5_0")
	if code != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("CompileStage: %d bytes, error %v, want only an error that wraps errors.ErrUnsupported", len(code), err)
	}
}

// TestDeviceDarwinTranslatedShaders draws on the Metal device with shaders that the package translates
// from TGSI to MSL, with the constants and the bindings that the decoder gives a draw: the vertex
// constants with the sys vector at buffer 16, the fragment constants at buffer 0, and the texture and
// the sampler of unit u at slot u of both stages.
func TestDeviceDarwinTranslatedShaders(t *testing.T) {
	dev, err := openDevice(DeviceOptions{})
	if err != nil {
		t.Fatalf("openDevice: %v", err)
	}
	defer dev.Close()
	if dev.ShaderLanguage() != gpu3d.ShaderMSL {
		t.Fatalf("ShaderLanguage = %d, want gpu3d.ShaderMSL", dev.ShaderLanguage())
	}
	if !dev.RequiresVertexBoundsCheck() {
		t.Error("RequiresVertexBoundsCheck = false, want true")
	}

	const side = 16
	// A quad over the target. Each vertex is a position and a second register of four floats.
	quad := func(v [4]float32) gpu3d.Buffer {
		t.Helper()
		var data []byte
		for _, p := range [][2]float32{{-1, -1}, {1, -1}, {-1, 1}, {-1, 1}, {1, -1}, {1, 1}} {
			data = append(data, floatBytes([4]float32{p[0], p[1], 0, 1})[:8]...)
			data = append(data, floatBytes(v)...)
		}
		buf, err := dev.NewBuffer(gpu3d.BufferDesc{Size: len(data), Usage: gpu3d.UsageVertex})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(buf.Close)
		if err := buf.Update(0, data); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	draw := func(name string, pair shaderPair, vb gpu3d.Buffer, constant [4]float32, textures []gpu3d.TextureBinding, want [4]byte) {
		t.Helper()
		target, err := dev.NewTexture(gpu3d.TextureDesc{Width: side, Height: side, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
		if err != nil {
			t.Fatal(err)
		}
		defer target.Close()
		p, err := dev.NewPipeline(gpu3d.PipelineDesc{
			VertexSource:   pair.vertexSource,
			FragmentSource: pair.fragmentSource,
			VertexEntry:    pair.vertexEntry,
			FragmentEntry:  pair.fragmentEntry,
			Attributes: []gpu3d.Attribute{
				{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
				{Slot: 1, Buffer: 0, Offset: 8, Format: gpu3d.FormatRGBA32F},
			},
			Blend:        gpu3d.Blend{WriteMask: 15},
			TargetFormat: gpu3d.FormatRGBA8,
		})
		if err != nil {
			t.Fatalf("%s: NewPipeline: %v", name, err)
		}
		defer p.Close()
		// The vertex constants are the declared vectors and the sys vector, as stageConstants gives them.
		vs := append(make([]byte, constantVector*pair.vertexConstants), floatBytes(sysVector(-1, false))...)
		fs := make([]byte, constantVector*pair.fragmentConstants)
		if pair.fragmentConstants > 0 {
			copy(fs, floatBytes(constant))
		}
		err = dev.Draw(gpu3d.DrawCall{
			Target:        target,
			Pipeline:      p,
			VertexBuffers: []gpu3d.VertexBuffer{{Buffer: vb, Stride: 24}},
			VSConstants:   vs,
			FSConstants:   fs,
			Viewport:      gpu3d.Viewport{W: side, H: side, MaxZ: 1},
			Scissor:       image.Rect(0, 0, side, side),
			Count:         6,
			VSTextures:    textures,
			FSTextures:    textures,
		})
		if err != nil {
			t.Fatalf("%s: Draw: %v", name, err)
		}
		got, err := target.Read(image.Rect(0, 0, side, side), 4*side)
		if err != nil {
			t.Fatalf("%s: Read: %v", name, err)
		}
		for i := 0; i < len(got); i += 4 {
			for ch := range 4 {
				if diff := int(got[i+ch]) - int(want[ch]); diff < -1 || diff > 1 {
					t.Fatalf("%s: texel %d is %v, want %v", name, i/4, got[i:i+4], want)
				}
			}
		}
		if err := dev.Lost(); err != nil {
			t.Fatalf("%s: Lost: %v", name, err)
		}
	}

	// The varying is the second register of each vertex.
	draw("color", mslPair(t, drawVS, drawFS, nil), quad([4]float32{0.2, 0.4, 0.6, 1}), [4]float32{}, nil, [4]byte{51, 102, 153, 255})

	// Each stage reads the texture of unit u: the vertex stage at the coordinate of the vertex, and the
	// fragment stage at the coordinate that the vertex stage read. The fragment stage adds a constant.
	tex, err := dev.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	if err != nil {
		t.Fatal(err)
	}
	defer tex.Close()
	if err := tex.Update(image.Rect(0, 0, 1, 1), []byte{51, 102, 153, 204}, 4); err != nil {
		t.Fatal(err)
	}
	half := quad([4]float32{0.5, 0.5, 0, 0})
	for _, u := range []int{0, 7, 15} {
		textures := make([]gpu3d.TextureBinding, u+1)
		textures[u] = gpu3d.TextureBinding{Texture: tex, Sampler: gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}}
		pair := mslPair(t, unitVS(u), unitFS(u, true), nil)
		draw("unit with a texture", pair, half, [4]float32{0.2, 0.2, 0.2, 0.2}, textures, [4]byte{102, 153, 204, 255})
		// Without a texture at the unit, both stages read (0, 0, 0, 0), so the color is the constant.
		draw("unit without a texture", pair, half, [4]float32{0.2, 0.4, 0.6, 0.8}, nil, [4]byte{51, 102, 153, 204})
	}
}
