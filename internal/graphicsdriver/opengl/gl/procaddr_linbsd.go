// Copyright 2022 The Ebitengine Authors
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

//go:build freebsd || linux || netbsd

package gl

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/ebitengine/purego"
)

var (
	libGL   uintptr
	libGLES uintptr
	libEGL  uintptr
)

func (c *defaultContext) init() error {
	var errs []error

	// Try OpenGL ES first. Some machines like Android and Raspberry Pi might work only with OpenGL ES.
	//
	// Do not use OpenGL ES for Steam, as overlays might not work properly (#3338).
	// With Steam, OpenGL (not ES) should be available anyway.
	if os.Getenv("SteamEnv") != "1" {
		for _, name := range []string{"libGLESv2.so", "libGLESv2.so.2", "libGLESv2.so.1", "libGLESv2.so.0"} {
			lib, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
			if err == nil {
				libGLES = lib
				c.isES = true
				return nil
			}
			errs = append(errs, fmt.Errorf("gl: Dlopen failed: name: %s: %w", name, err))
		}
	}

	// Try OpenGL next.
	// Usually libGL.so or libGL.so.1 is used. libGL.so.2 might exist only on NetBSD.
	// libOpenGL.so.0 / libOpenGL.so are included for pure Wayland GLVND systems without libGL.so.1.
	for _, name := range []string{"libGL.so", "libGL.so.2", "libGL.so.1", "libGL.so.0", "libOpenGL.so.0", "libOpenGL.so"} {
		lib, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err == nil {
			libGL = lib
			return nil
		}
		errs = append(errs, fmt.Errorf("gl: Dlopen failed: name: %s: %w", name, err))
	}

	errs = append([]error{fmt.Errorf("gl: failed to load libGL.so, libOpenGL.so, and libGLESv2.so: ")}, errs...)
	return errors.Join(errs...)
}

func (c *defaultContext) getProcAddress(name string) (uintptr, error) {
	if c.isES {
		return getProcAddressGLES(name)
	}
	return getProcAddressGL(name)
}

var (
	glXGetProcAddress func(name string) uintptr
	glXLoadOnce       sync.Once

	eglGetProcAddress func(name string) uintptr
	eglLoadOnce       sync.Once
)

func loadGLXGetProcAddress() func(string) uintptr {
	glXLoadOnce.Do(func() {
		if libGL == 0 {
			return
		}
		if _, err := purego.Dlsym(libGL, "glXGetProcAddress"); err == nil {
			purego.RegisterLibFunc(&glXGetProcAddress, libGL, "glXGetProcAddress")
		} else if _, err := purego.Dlsym(libGL, "glXGetProcAddressARB"); err == nil {
			purego.RegisterLibFunc(&glXGetProcAddress, libGL, "glXGetProcAddressARB")
		}
	})
	return glXGetProcAddress
}

func loadEGLGetProcAddress() func(string) uintptr {
	eglLoadOnce.Do(func() {
		for _, name := range []string{"libEGL.so.1", "libEGL.so"} {
			lib, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
			if err != nil {
				continue
			}
			if _, err := purego.Dlsym(lib, "eglGetProcAddress"); err == nil {
				libEGL = lib
				purego.RegisterLibFunc(&eglGetProcAddress, lib, "eglGetProcAddress")
				return
			}
		}
	})
	return eglGetProcAddress
}

func preferEGLForDesktopGL() bool {
	return os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != ""
}

func getProcAddressGL(name string) (uintptr, error) {
	var dlsymLibGL func(string) (uintptr, error)
	if libGL != 0 {
		dlsymLibGL = func(sym string) (uintptr, error) {
			return purego.Dlsym(libGL, sym)
		}
	}
	return resolveDesktopGLProcAddress(
		name,
		preferEGLForDesktopGL(),
		loadGLXGetProcAddress(),
		dlsymLibGL,
		loadEGLGetProcAddress,
	)
}

func getProcAddressGLES(name string) (uintptr, error) {
	if proc, err := purego.Dlsym(libGLES, name); err == nil && proc != 0 {
		return proc, nil
	}
	if eglGet := loadEGLGetProcAddress(); eglGet != nil {
		if proc := eglGet(name); proc != 0 {
			return proc, nil
		}
	}
	return 0, fmt.Errorf("gl: failed to find %s in libGLESv2 or via eglGetProcAddress", name)
}
