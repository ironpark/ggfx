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

//go:build darwin || freebsd || linux || netbsd || windows

package gl

import (
	"errors"
	"testing"
)

func TestDefaultContextCustomProcAddress(t *testing.T) {
	ctx := &defaultContext{}
	var queried []string
	ctx.SetProcAddressFunc(func(name string) uintptr {
		queried = append(queried, name)
		if name == "glFlush" {
			return 0xdeadbeef
		}
		return 0
	})

	g := procAddressGetter{ctx: ctx}
	if got := g.get("glFlush"); got != 0xdeadbeef {
		t.Fatalf("get(glFlush) = %#x, want 0xdeadbeef", got)
	}
	if err := g.error(); err != nil {
		t.Fatalf("unexpected error after custom hit: %v", err)
	}
	if len(queried) != 1 || queried[0] != "glFlush" {
		t.Fatalf("queried = %v, want [glFlush]", queried)
	}
}

func TestResolveWGLProcAddress(t *testing.T) {
	errMissingDLL := errors.New("opengl32.dll missing")
	errStaleWin32 := errors.New("ERROR_INVALID_DATA")
	errFallbackMissing := errors.New("proc not found in opengl32")

	// When wglGetProcAddress.Find fails, return error without calling WGL or fallback.
	t.Run("find_error", func(t *testing.T) {
		calledWGL, calledFallback := false, false
		got, err := resolveWGLProcAddress(
			func() error { return errMissingDLL },
			func() (uintptr, error) { calledWGL = true; return 0, nil },
			func() (uintptr, error) { calledFallback = true; return 0x100, nil },
		)
		if !errors.Is(err, errMissingDLL) || got != 0 {
			t.Fatalf("got (%#x, %v), want (0, %v)", got, err, errMissingDLL)
		}
		if calledWGL || calledFallback {
			t.Fatalf("unexpected calls: calledWGL=%v calledFallback=%v", calledWGL, calledFallback)
		}
	})

	// Valid non-sentinel address returns immediately without touching fallback, even with stale err.
	t.Run("valid_wgl_address", func(t *testing.T) {
		calledFallback := false
		got, err := resolveWGLProcAddress(
			func() error { return nil },
			func() (uintptr, error) { return 0x7ff00001, errStaleWin32 },
			func() (uintptr, error) { calledFallback = true; return 0x200, nil },
		)
		if err != nil || got != 0x7ff00001 {
			t.Fatalf("got (%#x, %v), want (0x7ff00001, nil)", got, err)
		}
		if calledFallback {
			t.Fatal("fallback should not be called on valid wglGetProcAddress result")
		}
	})

	// All 5 documented WGL failure sentinels must unconditionally fall back to opengl32.dll
	// regardless of stale non-ERROR_PROC_NOT_FOUND Win32 thread errors.
	for _, sentinel := range []uintptr{0, 1, 2, 3, ^uintptr(0)} {
		t.Run("sentinel_fallback", func(t *testing.T) {
			calledFallback := false
			got, err := resolveWGLProcAddress(
				func() error { return nil },
				func() (uintptr, error) { return sentinel, errStaleWin32 },
				func() (uintptr, error) { calledFallback = true; return 0xfeedface, nil },
			)
			if err != nil || got != 0xfeedface {
				t.Fatalf("sentinel %#x: got (%#x, %v), want (0xfeedface, nil)", sentinel, got, err)
			}
			if !calledFallback {
				t.Fatalf("sentinel %#x: expected fallback to be called", sentinel)
			}
		})
	}

	// Only return an error when the fallback lookup itself fails.
	t.Run("sentinel_and_fallback_fail", func(t *testing.T) {
		got, err := resolveWGLProcAddress(
			func() error { return nil },
			func() (uintptr, error) { return 0, errStaleWin32 },
			func() (uintptr, error) { return 0, errFallbackMissing },
		)
		if !errors.Is(err, errFallbackMissing) || got != 0 {
			t.Fatalf("got (%#x, %v), want (0, %v)", got, err, errFallbackMissing)
		}
	})
}

func TestResolveDesktopGLProcAddress(t *testing.T) {
	t.Run("non_wayland_glx_hit_skips_fallbacks", func(t *testing.T) {
		dlsymCalled, eglLoaded := false, false
		got, err := resolveDesktopGLProcAddress(
			"glDrawElements",
			false,
			func(string) uintptr { return 0x1111 },
			func(string) (uintptr, error) { dlsymCalled = true; return 0x2222, nil },
			func() func(string) uintptr { eglLoaded = true; return func(string) uintptr { return 0x3333 } },
		)
		if err != nil || got != 0x1111 {
			t.Fatalf("got (%#x, %v), want (0x1111, nil)", got, err)
		}
		if dlsymCalled || eglLoaded {
			t.Fatalf("unexpected fallback calls: dlsym=%v egl=%v", dlsymCalled, eglLoaded)
		}
	})

	t.Run("non_wayland_glx_zero_falls_back_to_libgl", func(t *testing.T) {
		eglLoaded := false
		got, err := resolveDesktopGLProcAddress(
			"glFlush",
			false,
			func(string) uintptr { return 0 },
			func(string) (uintptr, error) { return 0x2222, nil },
			func() func(string) uintptr { eglLoaded = true; return func(string) uintptr { return 0x3333 } },
		)
		if err != nil || got != 0x2222 {
			t.Fatalf("got (%#x, %v), want (0x2222, nil)", got, err)
		}
		if eglLoaded {
			t.Fatal("EGL should not be loaded when libGL dlsym succeeds")
		}
	})

	t.Run("non_wayland_glx_and_libgl_zero_falls_back_to_egl", func(t *testing.T) {
		got, err := resolveDesktopGLProcAddress(
			"glBindBufferRange",
			false,
			func(string) uintptr { return 0 },
			func(string) (uintptr, error) { return 0, errors.New("not in libGL") },
			func() func(string) uintptr { return func(string) uintptr { return 0x3333 } },
		)
		if err != nil || got != 0x3333 {
			t.Fatalf("got (%#x, %v), want (0x3333, nil)", got, err)
		}
	})

	t.Run("non_wayland_all_fail_returns_error", func(t *testing.T) {
		got, err := resolveDesktopGLProcAddress(
			"glNonExistent",
			false,
			func(string) uintptr { return 0 },
			func(string) (uintptr, error) { return 0, errors.New("missing") },
			func() func(string) uintptr { return func(string) uintptr { return 0 } },
		)
		if err == nil || got != 0 {
			t.Fatalf("got (%#x, %v), want (0, non-nil error)", got, err)
		}
	})

	t.Run("wayland_prefers_egl_then_libgl_then_glx", func(t *testing.T) {
		got, err := resolveDesktopGLProcAddress(
			"glFlush",
			true,
			func(string) uintptr { return 0x1111 },
			func(string) (uintptr, error) { return 0x2222, nil },
			func() func(string) uintptr { return func(string) uintptr { return 0x3333 } },
		)
		if err != nil || got != 0x3333 {
			t.Fatalf("wayland egl hit: got (%#x, %v), want (0x3333, nil)", got, err)
		}
		got, err = resolveDesktopGLProcAddress(
			"glFlush",
			true,
			func(string) uintptr { return 0x1111 },
			func(string) (uintptr, error) { return 0x2222, nil },
			func() func(string) uintptr { return func(string) uintptr { return 0 } },
		)
		if err != nil || got != 0x2222 {
			t.Fatalf("wayland libGL fallback: got (%#x, %v), want (0x2222, nil)", got, err)
		}
	})
}
