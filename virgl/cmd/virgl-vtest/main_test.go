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

package main

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
)

func TestCheckAddress(t *testing.T) {
	accepted := []string{
		"127.0.0.1:7200",
		"127.1.2.3:1",
		"[::1]:7200",
		"localhost:7200",
		"127.0.0.1:0",
	}
	refused := []string{
		"0.0.0.0:7200",
		":7200",
		"192.168.0.1:7200",
		"[::]:7200",
		"example.com:7200",
		"127.0.0.1",
		"127.0.0.1:65536",
		"127.0.0.1:x",
		"",
	}
	for _, addr := range accepted {
		if err := checkAddress(addr); err != nil {
			t.Errorf("checkAddress(%q) = %v, want nil", addr, err)
		}
	}
	for _, addr := range refused {
		if err := checkAddress(addr); err == nil {
			t.Errorf("checkAddress(%q) = nil, want an error", addr)
		}
	}
}

// canceledContext returns a context that has already ended. Run then returns
// after it starts the server, so a test does not keep a server running.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// verifyOneLine fails unless text is one line that starts with "virgl-vtest: " and contains want.
func verifyOneLine(t *testing.T, text, want string) {
	t.Helper()
	ok := strings.HasSuffix(text, "\n") &&
		strings.Count(text, "\n") == 1 &&
		strings.HasPrefix(text, "virgl-vtest: ") &&
		strings.Contains(text, want)
	if !ok {
		t.Errorf("stderr %q, want one line that starts with %q and contains %q", text, "virgl-vtest: ", want)
	}
}

func TestRunFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string // text of the one stderr line
	}{
		{"unknown flag", []string{"-nope"}, "flag provided but not defined: -nope"},
		{"extra argument", []string{"extra"}, `unexpected argument "extra"`},
		{"flag without value", []string{"-listen"}, "flag needs an argument: -listen"},
		{"wildcard host", []string{"-listen", "0.0.0.0:7200"}, "must be a loopback IP address or localhost"},
		{"missing port", []string{"-listen", "127.0.0.1"}, "needs a host and a port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(canceledContext(), c.args, &out, &errb)
			if code != 2 {
				t.Errorf("exit code %d, want 2", code)
			}
			if out.Len() != 0 {
				t.Errorf("stdout %q, want none", out.String())
			}
			verifyOneLine(t, errb.String(), c.want)
		})
	}

	t.Run("help", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run(canceledContext(), []string{"-h"}, &out, &errb)
		if code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
		if errb.Len() != 0 {
			t.Errorf("stderr %q, want none", errb.String())
		}
		for _, want := range []string{"Usage: virgl-vtest", "-listen", "-warp", "without confinement"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("usage does not contain %q", want)
			}
		}
	})
}

// verifyAdapterLine fails the test unless out is the line that the command prints at its start. The line
// names the adapter and the loopback address.
func verifyAdapterLine(t *testing.T, out string) {
	t.Helper()
	if !strings.HasPrefix(out, "virgl-vtest: ") || !strings.Contains(out, " on 127.0.0.1:") || !strings.HasSuffix(out, "\n") {
		t.Errorf("stdout %q, want the adapter line on 127.0.0.1", out)
	}
}

// TestRunPlatform tests the flag -warp on each system. Windows has the software adapter, so the command
// starts. On each other system the flag is not supported, so the command ends with one error line that
// holds the text of errors.ErrUnsupported. These are macOS, 64-bit Linux, where the Vulkan device refuses
// the option before it loads Vulkan, and each system without a device, as 32-bit Linux is. So the test
// needs no Vulkan on Linux. The context has already ended, so a Windows run returns at once.
func TestRunPlatform(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(canceledContext(), []string{"-warp", "-listen", "127.0.0.1:0"}, &out, &errb)
	if runtime.GOOS == "windows" {
		if code != 0 {
			t.Fatalf("exit code %d, want 0; stderr %q", code, errb.String())
		}
		verifyAdapterLine(t, out.String())
		if errb.Len() != 0 {
			t.Errorf("stderr %q, want none", errb.String())
		}
		return
	}
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	if out.Len() != 0 {
		t.Errorf("stdout %q, want none", out.String())
	}
	verifyOneLine(t, errb.String(), errors.ErrUnsupported.Error())
}

func TestLogLine(t *testing.T) {
	cases := []struct {
		name, msg, want string
	}{
		{"plain text", "read header: EOF", "virgl-vtest: connection 7: read header: EOF"},
		{"control characters", "a\tb\nc\x1b[0m", "virgl-vtest: connection 7: a?b?c?[0m"},
		{"invalid UTF-8", "\xff\xfe", "virgl-vtest: connection 7: ??"},
		{"valid UTF-8 is kept", "café �", "virgl-vtest: connection 7: café �"},
		{"cut at 512 bytes", strings.Repeat("x", 600), "virgl-vtest: connection 7: " + strings.Repeat("x", 512)},
		{"cut inside a rune", "x" + strings.Repeat("é", 300), "virgl-vtest: connection 7: x" + strings.Repeat("é", 255) + "?"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := logLine(7, c.msg); got != c.want {
				t.Errorf("logLine(7, %q) = %q, want %q", c.msg, got, c.want)
			}
		})
	}
}

func TestRendererName(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "NVIDIA GeForce GTX 1660 Ti", "NVIDIA GeForce GTX 1660 Ti"},
		{"control chars stripped", "GPU\t\n\x00Name\x1b", "GPUName"},
		{"cut at 63 ASCII bytes", strings.Repeat("a", 70), strings.Repeat("a", 63)},
		{"cut on UTF-8 boundary", strings.Repeat("가", 25), strings.Repeat("가", 21)}, // 21*3 = 63 bytes
		{"cut before partial 3-byte rune", "x" + strings.Repeat("가", 25), "x" + strings.Repeat("가", 20)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rendererName(c.in); got != c.want {
				t.Errorf("rendererName(%q) = %q (%d B), want %q (%d B)", c.in, got, len(got), c.want, len(c.want))
			}
		})
	}
}
