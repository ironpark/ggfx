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

//go:build windows

package gl

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsWGLProcAddressFallbackIgnoresStaleErrors(t *testing.T) {
	staleErrors := []error{
		nil,
		windows.ERROR_SUCCESS,
		windows.ERROR_PROC_NOT_FOUND,
		windows.ERROR_INVALID_DATA,
		windows.ERROR_MOD_NOT_FOUND,
		windows.ERROR_ACCESS_DENIED,
	}
	sentinels := []uintptr{0, 1, 2, 3, ^uintptr(0)}

	for _, sentinel := range sentinels {
		for _, staleErr := range staleErrors {
			got, err := resolveWGLProcAddress(
				func() error { return nil },
				func() (uintptr, error) { return sentinel, staleErr },
				func() (uintptr, error) { return 0x12345678, nil },
			)
			if err != nil || got != 0x12345678 {
				t.Fatalf("sentinel=%#x staleErr=%v: got (%#x, %v), want (0x12345678, nil)", sentinel, staleErr, got, err)
			}
		}
	}

	// Missing opengl32.dll returns Find's error cleanly without panicking.
	got, err := resolveWGLProcAddress(
		func() error { return windows.ERROR_MOD_NOT_FOUND },
		func() (uintptr, error) {
			t.Fatal("callWGL must not be invoked when Find fails")
			return 0, nil
		},
		func() (uintptr, error) {
			t.Fatal("fallback must not be invoked when Find fails")
			return 0, nil
		},
	)
	if !errors.Is(err, windows.ERROR_MOD_NOT_FOUND) || got != 0 {
		t.Fatalf("missing dll: got (%#x, %v), want (0, ERROR_MOD_NOT_FOUND)", got, err)
	}
}
