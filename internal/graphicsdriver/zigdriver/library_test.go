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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultLibraryCandidates(t *testing.T) {
	const exeDir = "/opt/app/bin"
	const embedded = "/cache/ggfx/driver-0123/lib"

	darwin := defaultLibraryCandidates("darwin", embedded, exeDir)
	wantDarwin := []libCandidate{
		{path: embedded, embedded: true},
		{path: filepath.Join(exeDir, "libggfx_driver.dylib")},
		{path: filepath.Join(exeDir, "..", "Frameworks", "libggfx_driver.dylib")},
		{path: "libggfx_driver.dylib"},
	}
	if !equalCandidates(darwin, wantDarwin) {
		t.Errorf("darwin candidates = %v, want %v", darwin, wantDarwin)
	}

	linux := defaultLibraryCandidates("linux", "", exeDir)
	wantLinux := []libCandidate{
		{path: filepath.Join(exeDir, "libggfx_driver.so")},
		{path: "libggfx_driver.so"},
	}
	if !equalCandidates(linux, wantLinux) {
		t.Errorf("linux candidates = %v, want %v", linux, wantLinux)
	}

	windows := defaultLibraryCandidates("windows", "", "")
	if want := []libCandidate{{path: "ggfx_driver.dll"}}; !equalCandidates(windows, want) {
		t.Errorf("windows candidates = %v, want %v", windows, want)
	}
}

func equalCandidates(a, b []libCandidate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCheckLibraryPathWithoutPin(t *testing.T) {
	// Without a pin every candidate, bare names included, goes to the loader unchanged.
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, path := range []string{libFileNameFor(goos), "lib/" + libFileNameFor(goos)} {
			if got, err := checkLibraryPath(goos, libCandidate{path: path}, nil); err != nil || got != path {
				t.Errorf("checkLibraryPath(%s, %q) = %q, %v, want the path unchanged", goos, path, got, err)
			}
		}
	}
}

func TestLibraryPin(t *testing.T) {
	prev := LibrarySHA256
	t.Cleanup(func() { LibrarySHA256 = prev })

	sumA := sha256.Sum256([]byte("a"))
	sumB := sha256.Sum256([]byte("b"))

	LibrarySHA256 = ""
	t.Setenv("GGFX_DRIVER_LIB_SHA256", "")
	if pin, err := libraryPin(); pin != nil || err != nil {
		t.Errorf("libraryPin() = %v, %v with no pin, want nil, nil", pin, err)
	}

	t.Setenv("GGFX_DRIVER_LIB_SHA256", strings.ToUpper(hex.EncodeToString(sumB[:])))
	if pin, err := libraryPin(); err != nil || pin == nil || *pin != sumB {
		t.Errorf("libraryPin() = %v, %v, want the environment's digest", pin, err)
	}

	// The linked pin wins over the environment's.
	LibrarySHA256 = hex.EncodeToString(sumA[:])
	if pin, err := libraryPin(); err != nil || pin == nil || *pin != sumA {
		t.Errorf("libraryPin() = %v, %v, want the linked digest", pin, err)
	}

	// A malformed pin fails closed rather than being ignored.
	for _, bad := range []string{"abc", hex.EncodeToString(sumA[:]) + "00", strings.Repeat("zz", sha256.Size)} {
		LibrarySHA256 = bad
		if pin, err := libraryPin(); pin != nil || !errors.Is(err, ErrLibraryHashMismatch) {
			t.Errorf("libraryPin() with %q = %v, %v, want ErrLibraryHashMismatch", bad, pin, err)
		}
	}
}

// stubLibraryOpen replaces the dynamic loader with one that accepts any path as an ABI v3
// library and records the paths it was asked to open.
func stubLibraryOpen(t *testing.T) *[]string {
	t.Helper()
	origOpen, origLookup, origClose, origCallABI := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	t.Cleanup(func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origCallABI
	})
	var opened []string
	openLibraryHandleFn = func(path string) (string, uintptr, error) {
		opened = append(opened, path)
		return path, 0xF00D, nil
	}
	lookupLibrarySymbolFn = func(uintptr, string) (uintptr, error) { return 0x1000, nil }
	closeLibraryFn = func(uintptr) {}
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	return &opened
}

func forgetCachedLibrary(path string) {
	libCacheMu.Lock()
	delete(libCache, path)
	libCacheMu.Unlock()
}

func TestLibraryHashPin(t *testing.T) {
	prevSum, prevPath := LibrarySHA256, LibraryPath
	t.Cleanup(func() { LibrarySHA256, LibraryPath = prevSum, prevPath })
	LibraryPath = ""
	opened := stubLibraryOpen(t)

	dir := t.TempDir()
	path := filepath.Join(dir, libFileName())
	content := []byte("pretend this is the driver library")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forgetCachedLibrary(path) })
	good := sha256.Sum256(content)
	bad := sha256.Sum256([]byte("some other library"))

	t.Run("mismatch is never opened", func(t *testing.T) {
		*opened = nil
		LibrarySHA256 = hex.EncodeToString(bad[:])
		t.Setenv("GGFX_DRIVER_LIB", path)
		t.Setenv("GGFX_DRIVER_LIB_SHA256", "")
		if _, err := loadLibrary(""); !errors.Is(err, ErrLibraryHashMismatch) {
			t.Fatalf("loadLibrary = %v, want ErrLibraryHashMismatch", err)
		}
		if len(*opened) != 0 {
			t.Fatalf("dynamic loader opened %v despite the hash mismatch", *opened)
		}
	})

	t.Run("environment cannot override linked pin", func(t *testing.T) {
		*opened = nil
		LibrarySHA256 = hex.EncodeToString(bad[:])
		t.Setenv("GGFX_DRIVER_LIB", path)
		t.Setenv("GGFX_DRIVER_LIB_SHA256", hex.EncodeToString(good[:]))
		if _, err := loadLibrary(""); !errors.Is(err, ErrLibraryHashMismatch) {
			t.Fatalf("loadLibrary = %v, want ErrLibraryHashMismatch", err)
		}
		if len(*opened) != 0 {
			t.Fatalf("dynamic loader opened %v despite the hash mismatch", *opened)
		}
	})

	t.Run("environment pin applies without a linked pin", func(t *testing.T) {
		*opened = nil
		LibrarySHA256 = ""
		t.Setenv("GGFX_DRIVER_LIB", path)
		t.Setenv("GGFX_DRIVER_LIB_SHA256", hex.EncodeToString(bad[:]))
		if _, err := loadLibrary(""); !errors.Is(err, ErrLibraryHashMismatch) {
			t.Fatalf("loadLibrary = %v, want ErrLibraryHashMismatch", err)
		}
		if len(*opened) != 0 {
			t.Fatalf("dynamic loader opened %v despite the hash mismatch", *opened)
		}
	})

	t.Run("match opens the hashed file", func(t *testing.T) {
		*opened = nil
		LibrarySHA256 = hex.EncodeToString(good[:])
		t.Setenv("GGFX_DRIVER_LIB", path)
		t.Setenv("GGFX_DRIVER_LIB_SHA256", "")
		lib, err := loadLibrary("")
		if err != nil {
			t.Fatalf("loadLibrary = %v, want success", err)
		}
		if len(*opened) != 1 || (*opened)[0] != path {
			t.Fatalf("dynamic loader opened %v, want exactly [%s]", *opened, path)
		}
		if lib.path != path {
			t.Errorf("library path = %q, want %q", lib.path, path)
		}
	})

	t.Run("relative path is made absolute before hashing", func(t *testing.T) {
		t.Chdir(dir)
		pin := good
		got, err := checkLibraryPath("linux", libCandidate{path: "./" + libFileName()}, &pin)
		if err != nil {
			t.Fatalf("checkLibraryPath = %v, want success", err)
		}
		if want, _ := filepath.Abs(libFileName()); got != want {
			t.Errorf("checkLibraryPath = %q, want the absolute path %q", got, want)
		}
	})

	t.Run("search-path names are refused", func(t *testing.T) {
		pin := good
		for _, goos := range []string{"linux", "windows"} {
			if _, err := checkLibraryPath(goos, libCandidate{path: libFileNameFor(goos)}, &pin); !errors.Is(err, ErrBackendUnavailable) {
				t.Errorf("checkLibraryPath(%s, bare name) with pin = %v, want ErrBackendUnavailable", goos, err)
			}
		}
	})

	t.Run("embedded library is exempt", func(t *testing.T) {
		pin := bad
		if got, err := checkLibraryPath("darwin", libCandidate{path: path, embedded: true}, &pin); err != nil || got != path {
			t.Errorf("checkLibraryPath(embedded) = %q, %v, want %q, nil", got, err, path)
		}
	})

	t.Run("missing file is not a mismatch", func(t *testing.T) {
		pin := good
		_, err := checkLibraryPath("darwin", libCandidate{path: filepath.Join(dir, "missing.dylib")}, &pin)
		if !errors.Is(err, ErrBackendUnavailable) || errors.Is(err, ErrLibraryHashMismatch) {
			t.Errorf("checkLibraryPath(missing) = %v, want ErrBackendUnavailable only", err)
		}
	})
}
