// Copyright 2020 The Ebiten Authors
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

package graphicscommand

import (
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

var nextShaderID = 1

func genNextShaderID() int {
	id := nextShaderID
	nextShaderID++
	return id
}

type Shader struct {
	shader graphicsdriver.Shader
	state  proxyState
	ir     *shader.Program
	id     int

	// failed mirrors state == proxyFailed for readers off the render thread (see IsFailed). It is
	// set only on the render thread and never cleared: a failed shader never becomes live again.
	failed atomic.Bool

	// regionBounded reports whether the shader reads its source images only within the regions
	// given with a draw, or one pixel past their edges (see NewRegionBoundedShader).
	regionBounded bool

	// name is used only for logging.
	name string
}

// markFailed demotes s to proxyFailed after its driver shader could not be created (or its
// creation never ran). It must be called on the render thread.
func (s *Shader) markFailed() {
	s.shader = nil
	s.state = proxyFailed
	s.failed.Store(true)
}

// IsFailed reports whether s's driver shader failed to be created, so s can never be drawn with
// and must be replaced by a new Shader. It is safe to call from any goroutine.
func (s *Shader) IsFailed() bool {
	return s.failed.Load()
}

// internalUniformMask returns the conservative 7-bit bitmask of internal uniform members reachable
// by s, defaulting to InternalUniformAll when s or its IR is nil.
func (s *Shader) internalUniformMask() shader.InternalUniformMask {
	if s == nil || s.ir == nil {
		return shader.InternalUniformAll
	}
	return s.ir.InternalUniformMask()
}

// readsRegions reports whether the shader reads the destination region and the source regions of
// the internal uniform block. Draws that differ in a region it does not read have the same
// uniforms once FilterInternalUniforms has zeroed it. A shader without an IR is taken to read both.
func (s *Shader) readsRegions() (dst, src bool) {
	if s == nil || s.ir == nil {
		return true, true
	}
	return s.ir.ReadsDstRegion, s.ir.ReadsSrcRegions
}

// NewShader returns a shader of ir. A draw with it is taken to read anywhere on its source
// images, as src0_unsafe_at and textureLoad can, which keeps later pixel writes to them from being
// hoisted ahead of the draw (see Image.flushBufferedWritePixels).
func NewShader(ir *shader.Program, name string) *Shader {
	return newShader(ir, name, false)
}

// NewRegionBoundedShader is NewShader for a shader known to read its source images only within the
// source regions given with each draw, or one pixel past their edges for filtering, as the
// built-in filter shaders do. Pixel writes outside those regions may then be hoisted ahead of its
// draws.
func NewRegionBoundedShader(ir *shader.Program, name string) *Shader {
	return newShader(ir, name, true)
}

func newShader(ir *shader.Program, name string, regionBounded bool) *Shader {
	s := &Shader{
		ir:            ir,
		id:            genNextShaderID(),
		name:          name,
		regionBounded: regionBounded,
	}
	c := &newShaderCommand{
		result: s,
		ir:     ir,
	}
	theCommandQueueManager.enqueueCommand(c)
	return s
}

func (s *Shader) Dispose() {
	c := &disposeShaderCommand{
		target: s,
	}
	theCommandQueueManager.enqueueCommand(c)
}

// ReadsSourceRegions reports whether the shader reads the regions of its source images: draws from
// different regions of one image can be merged into one only when it does not, as the regions are
// then zeroed out of their uniforms (see EnqueueDrawTrianglesCommand).
func (s *Shader) ReadsSourceRegions() bool {
	_, src := s.readsRegions()
	return src
}

func (s *Shader) is3D() bool {
	return s != nil && s.ir != nil && s.ir.Is3D
}
