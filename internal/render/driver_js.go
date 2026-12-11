// Copyright 2015 Hajime Hoshi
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

package render

import (
	"fmt"
	"syscall/js"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl"
)

// forceSingleThread reports whether the graphics commands always run on the goroutine that
// flushes them, whatever Options.SingleThread says. The browser has one thread, and WebGL is
// driven from the JavaScript event loop's callbacks, which must not wait on a goroutine of the
// renderer's own.
const forceSingleThread = true

// newGraphicsDriverFor returns no driver for WebGL: newGraphicsDriverForSurface creates it, with
// the canvas the first surface is made for.
func newGraphicsDriverFor(lib GraphicsLibrary, o *Options) (graphicsdriver.Graphics, error) {
	if lib == GraphicsLibraryOpenGL {
		return nil, nil
	}
	return nil, errUnsupported(lib)
}

func newGraphicsDriverForSurface(desc graphicsdriver.SurfaceDescriptor, o *Options) (graphicsdriver.Graphics, error) {
	if desc.Kind != graphicsdriver.SurfaceKindCanvas {
		return nil, fmt.Errorf("render: a WebGL surface needs SurfaceKindCanvas but got %s", desc.Kind)
	}
	return opengl.NewGraphics(js.Value(desc.Canvas), o.ColorSpace)
}

func newAutoGraphicsDriver(o *Options) (graphicsdriver.Graphics, GraphicsLibrary, error) {
	g, err := newGraphicsDriverFor(GraphicsLibraryOpenGL, o)
	return g, GraphicsLibraryOpenGL, err
}
