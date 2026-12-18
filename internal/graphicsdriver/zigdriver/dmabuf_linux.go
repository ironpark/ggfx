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

//go:build linux && !android && (amd64 || arm64)

package zigdriver

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func linuxDevMajor(rdev uint64) int64 {
	return int64(((rdev >> 8) & 0xfff) | ((rdev >> 32) &^ 0xfff))
}

func linuxDevMinor(rdev uint64) int64 {
	return int64((rdev & 0xff) | ((rdev >> 12) &^ 0xff))
}

// resolveDRMRenderNode resolves a Linux DRM render device (major, minor) to its
// /dev/dri/renderD* path by inspecting device nodes in /dev/dri, falling back to
// the standard Linux DRM minor naming convention when /dev/dri cannot be enumerated.
func resolveDRMRenderNode(major, minor int64) string {
	const driDir = "/dev/dri"
	entries, err := os.ReadDir(driDir)
	if err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "renderD") {
				continue
			}
			full := filepath.Join(driDir, name)
			var st syscall.Stat_t
			if err := syscall.Stat(full, &st); err != nil {
				continue
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFCHR {
				continue
			}
			rdev := uint64(st.Rdev)
			if linuxDevMajor(rdev) == major && linuxDevMinor(rdev) == minor {
				return full
			}
		}
	}
	return fallbackDRMRenderNode(major, minor)
}
