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
	"fmt"
	"runtime"
	"strings"
	"testing"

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
	wantErr(t, first.Submit(indexedDraw(6, -1)), "test compiler")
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
