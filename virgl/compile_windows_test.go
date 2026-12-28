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
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/proto"
)

// TestDeviceDecoderCompileOption verifies that NewDeviceDecoder passes the option Compile to its device.
// While the option fails with an error that wraps ErrCompilerUnavailable, the draw of the scene fails.
// The device does not record that error, so the next draw compiles both stages and draws the scene.
func TestDeviceDecoderCompileOption(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var calls []string
	down := true
	compile := func(src, entry, target string) ([]byte, error) {
		calls = append(calls, target)
		if down {
			return nil, fmt.Errorf("test compiler: %w", ErrCompilerUnavailable)
		}
		return CompileStage(src, entry, target)
	}
	root, _, err := NewDeviceDecoder(DeviceOptions{WARP: true, Compile: compile})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	t.Cleanup(root.Close)
	mustCreateResource(t, root, texArgs(1, proto.FormatB8G8R8A8Unorm, 8, 8))
	mustCreateResource(t, root, bufArgs(2, 96))
	mustCreateResource(t, root, bufArgs(3, 12))
	putBytes(t, root, bufBox(2, 0, 96), sceneVertices([4]float32{1, 0, 0, 0.5}))
	putBytes(t, root, bufBox(3, 0, 12), sceneIndices())

	first := mustSibling(t, root)
	mustAttach(t, first, 1, 2, 3)
	submitSceneState(t, first)
	err = first.Submit(indexedDraw(6, -1))
	wantErr(t, err, "test compiler")
	if !errors.Is(err, ErrCompilerUnavailable) {
		t.Errorf("the error of Submit %q does not wrap ErrCompilerUnavailable", err)
	}
	if len(calls) != 1 {
		t.Fatalf("the failed draw compiled %v, want one stage", calls)
	}

	down = false
	second := mustSibling(t, root)
	mustAttach(t, second, 1, 2, 3)
	submitSceneState(t, second)
	mustSubmit(t, second, indexedDraw(6, -1))
	wantImage(t, "the draw after the compiler is back", readScene(t, root), 8, sceneExpect(sceneFirst), 2)
	if want := []string{"vs_5_0", "vs_5_0", "ps_5_0"}; fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Errorf("the option compiled %v, want %v: the device recorded a failure of the compiler", calls, want)
	}
}

// TestDecoderReusesBytecodeAfterClose replays the scene twice on one device, each time with a new
// decoder. The first decoder closes its pipelines at its end. The second decoder makes its pipelines
// without a compile, and it gives the replies of the first decoder.
func TestDecoderReusesBytecodeAfterClose(t *testing.T) {
	const scene = "testdata/limited/scene.stream"
	for _, c := range []struct {
		name string
		warp bool
	}{{"WARP", true}, {"hardware", false}} {
		t.Run(c.name, func(t *testing.T) {
			compiles := 0
			d, err := d3d11.NewDevice3D(d3d11.Device3DOptions{WARP: c.warp, Compile: func(src, entry, target string) ([]byte, error) {
				compiles++
				return d3d11.CompileStage(src, entry, target)
			}})
			if err != nil && !c.warp {
				t.Skipf("no hardware device: %v", err)
			} else if err != nil {
				t.Fatalf("WARP device: %v", err)
			}
			t.Cleanup(d.Close)

			first := replayRecording(t, scene, newDecoder(d))
			_, replies := splitRecording(t, scene)
			verifyDrawReplies(t, first, replies, d.AdapterName())
			n := compiles
			if n == 0 {
				t.Fatal("the first replay compiled no stage")
			}

			second := replayRecording(t, scene, newDecoder(d))
			if compiles != n {
				t.Errorf("the second replay compiled %d stages, want 0", compiles-n)
			}
			if !bytes.Equal(second, first) {
				t.Error("the replies of the second replay differ from the replies of the first replay")
			}
		})
	}
}

// TestCompileStage verifies that CompileStage gives the bytecode of a text and the same bytes for a
// second call. A broken text gives an error with the compiler text.
func TestCompileStage(t *testing.T) {
	const ps = "float4 main() : SV_Target { return float4(1, 0, 0, 1); }\n"
	first, err := CompileStage(ps, "main", "ps_5_0")
	if err != nil || len(first) == 0 {
		t.Fatalf("CompileStage: %d bytes, %v", len(first), err)
	}
	second, err := CompileStage(ps, "main", "ps_5_0")
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("the second CompileStage gave %d other bytes, %v", len(second), err)
	}
	if _, err := CompileStage("float4 main() : SV_Target { return notDeclared; }", "main", "ps_5_0"); err == nil {
		t.Fatal("CompileStage of a broken text gave no error")
	} else if !strings.Contains(err.Error(), "notDeclared") {
		t.Fatalf("CompileStage of a broken text: error %q, want the text of the compiler", err)
	}
}

// TestDeviceDecoderBuiltinCompileUnavailable verifies that built-in shader compile failures during
// depth texture CreateResource and flipped BLIT both wrap ErrCompilerUnavailable and sanitize long
// compiler error texts.
func TestDeviceDecoderBuiltinCompileUnavailable(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	long := strings.Repeat("x", 8192) + "\x00\x1b"
	compile := func(src, entry, target string) ([]byte, error) {
		return nil, fmt.Errorf("%s: %w", long, ErrCompilerUnavailable)
	}
	dec, _, err := NewDeviceDecoder(DeviceOptions{WARP: true, Compile: compile})
	if err != nil {
		t.Fatalf("NewDeviceDecoder: %v", err)
	}
	t.Cleanup(dec.Close)

	// 1. Depth texture CreateResource triggers built-in depthClearHLSL compile.
	depthArgs := texArgs(1, proto.FormatS8UintZ24Unorm, 8, 8)
	depthArgs.Bind = proto.BindDepthStencil
	err = dec.CreateResource(depthArgs)
	if !errors.Is(err, ErrCompilerUnavailable) {
		t.Fatalf("CreateResource(depth) err = %v, want wrapping ErrCompilerUnavailable", err)
	}
	if len(err.Error()) > 4500 || strings.ContainsAny(err.Error(), "\x00\x1b") {
		t.Errorf("CreateResource(depth) error was not sanitized/truncated: len=%d", len(err.Error()))
	}

	// 2. Flipped BLIT triggers built-in copyHLSL compile.
	srcTex := texArgs(2, proto.FormatR8G8B8A8Unorm, 8, 8)
	srcTex.Bind = proto.BindSamplerView
	dstTex := texArgs(3, proto.FormatR8G8B8A8Unorm, 8, 8)
	dstTex.Bind = proto.BindRenderTarget
	mustCreateResource(t, dec, srcTex)
	mustCreateResource(t, dec, dstTex)
	neg8 := int32(-8)
	blit := cmdWords(proto.CmdBlit, 0,
		0xf, 0, 0,
		3, 0, proto.FormatR8G8B8A8Unorm, 0, 0, 0, 8, 8, 1, // dst box (9 words)
		2, 0, proto.FormatR8G8B8A8Unorm, 0, 8, 0, 8, uint32(neg8), 1, // src box flipped Y (9 words)
	)
	err = dec.Submit(blit)
	if !errors.Is(err, ErrCompilerUnavailable) {
		t.Fatalf("Submit(flipped BLIT) err = %v, want wrapping ErrCompilerUnavailable", err)
	}
	if len(err.Error()) > 4500 || strings.ContainsAny(err.Error(), "\x00\x1b") {
		t.Errorf("Submit(flipped BLIT) error was not sanitized/truncated: len=%d", len(err.Error()))
	}
}
