// Copyright 2023 The Ebitengine Authors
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

//go:build !js && !playstation5

package gl

import (
	"fmt"
)

type procAddressGetter struct {
	ctx *defaultContext
	err error
}

func (p *procAddressGetter) get(name string) uintptr {
	if p.ctx.customGetProc != nil {
		if proc := p.ctx.customGetProc(name); proc != 0 {
			return proc
		}
	}
	proc, err := p.ctx.getProcAddress(name)
	if err != nil {
		p.err = fmt.Errorf("gl: %s is missing: %w", name, err)
		return 0
	}
	if proc == 0 {
		p.err = fmt.Errorf("gl: %s is missing", name)
		return 0
	}
	return proc
}

func (p *procAddressGetter) error() error {
	return p.err
}

// isWGLInvalidProcAddress reports whether r is one of the documented wglGetProcAddress failure
// sentinel return values (0, 1, 2, 3, or -1).
func isWGLInvalidProcAddress(r uintptr) bool {
	return r == 0 || r == 1 || r == 2 || r == 3 || r == ^uintptr(0)
}

// resolveWGLProcAddress resolves a GL symbol via wglGetProcAddress, falling back unconditionally
// to opengl32.dll lookup whenever wglGetProcAddress returns a failure sentinel (regardless of
// whatever Win32 thread error GetLastError returned).
func resolveWGLProcAddress(
	findWGL func() error,
	callWGL func() (uintptr, error),
	fallback func() (uintptr, error),
) (uintptr, error) {
	if err := findWGL(); err != nil {
		return 0, err
	}
	r, _ := callWGL()
	if !isWGLInvalidProcAddress(r) {
		return r, nil
	}
	return fallback()
}

// resolveDesktopGLProcAddress resolves a desktop GL symbol on Linux/BSD with fallbacks across
// GLX, libGL dlsym, and EGL in the order appropriate for Wayland vs non-Wayland environments.
func resolveDesktopGLProcAddress(
	name string,
	preferEGL bool,
	glxGet func(string) uintptr,
	dlsymLibGL func(string) (uintptr, error),
	loadEGL func() func(string) uintptr,
) (uintptr, error) {
	if preferEGL || glxGet == nil {
		if eglGet := loadEGL(); eglGet != nil {
			if proc := eglGet(name); proc != 0 {
				return proc, nil
			}
		}
		if dlsymLibGL != nil {
			if proc, err := dlsymLibGL(name); err == nil && proc != 0 {
				return proc, nil
			}
		}
		if glxGet != nil {
			if proc := glxGet(name); proc != 0 {
				return proc, nil
			}
		}
		return 0, fmt.Errorf("gl: failed to find %s via eglGetProcAddress, libGL, or glXGetProcAddress", name)
	}

	if proc := glxGet(name); proc != 0 {
		return proc, nil
	}
	if dlsymLibGL != nil {
		if proc, err := dlsymLibGL(name); err == nil && proc != 0 {
			return proc, nil
		}
	}
	if eglGet := loadEGL(); eglGet != nil {
		if proc := eglGet(name); proc != 0 {
			return proc, nil
		}
	}
	return 0, fmt.Errorf("gl: failed to find %s via glXGetProcAddress, libGL, or eglGetProcAddress", name)
}
