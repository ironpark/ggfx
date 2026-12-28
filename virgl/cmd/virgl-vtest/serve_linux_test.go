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

package main

import (
	"errors"
	"testing"
)

// TestOpenDecoderWARP verifies that the software adapter is an error on Linux. The flag -warp is for
// Windows only. A device that ignored the flag would draw on the GPU that the caller did not ask for, and
// a device that took it for the software device of the Vulkan driver would compile guest shaders on the
// processor without the variable GGFX_VIRGL_VULKAN=cpu. The error wraps errors.ErrUnsupported, and no
// device stays open.
func TestOpenDecoderWARP(t *testing.T) {
	dec, name, err := openDecoder(true)()
	if err == nil {
		dec.Close()
		t.Fatalf("openDecoder(true) opened the adapter %q, want an error", name)
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("openDecoder(true): %v, want an error that wraps errors.ErrUnsupported", err)
	}
	if dec != nil || name != "" {
		t.Fatalf("openDecoder(true) returned the decoder %v and the name %q with its error", dec, name)
	}
}
