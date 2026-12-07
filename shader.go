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

package ggfx

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/shader"
)

// Shader represents a compiled shader program.
//
// For the details about shaders, see docs/shaders.md.
type Shader struct {
	shader *atlas.Shader
}

// NewShader compiles a WGSL fragment shader source and returns the resulting Shader.
//
// For the shader language and built-in bindings, see docs/shaders.md.
func NewShader(src []byte) (*Shader, error) {
	return newShader(src, "")
}

// NewShader3D compiles a 3D WGSL shader source defining `fn vertex(v: Vertex3D) -> VertexOut3D`
// and `fn fragment(v: Fragment3D) -> vec4f` and returns the resulting Shader.
//
// 3D shaders are drawn with [Image.DrawTrianglesShader] (using [Vertex3D] to pack attributes)
// and cannot be passed to [Image.DrawRectShader]. User vertex shaders output clip-space
// coordinates with Y-up, Z in [0, w], and counter-clockwise front-facing winding; ggfx adapts
// Y orientation, depth range, and sub-image destination regions automatically per backend.
// Source textures may only be read in the fragment stage; reading them in the vertex stage
// returns a compile error.
//
// For the full 3D shader contract, helpers, and supported backends, see docs/shaders.md.
func NewShader3D(src []byte) (*Shader, error) {
	program, err := shader.CompileUser3D(src)
	if err != nil {
		return nil, err
	}
	return &Shader{
		shader: atlas.NewShader(program, ""),
	}, nil
}

// Is3D reports whether the shader was created with [NewShader3D].
func (s *Shader) Is3D() bool {
	return s != nil && s.shader != nil && s.shader.Is3D()
}

func newShader(src []byte, name string) (*Shader, error) {
	program, err := shader.CompileUser(src)
	if err != nil {
		return nil, err
	}
	return &Shader{
		shader: atlas.NewShader(program, name),
	}, nil
}

// Dispose permanently releases the shader's resources.
//
// Unlike [Shader.Deallocate], a disposed shader cannot be used again: drawing with it or calling
// [Shader.NewUniforms], [Uniforms.Set], [Uniforms.SetSlice], or [Uniforms.SetBool] on a [Uniforms]
// created from it panics ([Uniforms.Reset] continues to zero its buffer). Calling Dispose more
// than once is a no-op.
func (s *Shader) Dispose() {
	if s.shader == nil {
		return
	}
	s.shader.Deallocate()
	s.shader = nil
}

func (s *Shader) isDisposed() bool {
	return s.shader == nil
}

// Deallocate releases the shader's GPU state while leaving the shader reusable.
// If the shader is drawn with again later, its GPU state is re-created automatically.
// To release the shader permanently, use [Shader.Dispose].
//
// Usually, you don't have to call Deallocate since the internal state is automatically released by GC.
// However, if you are sure that the shader is no longer used but not sure how this shader object is referred,
// you can call Deallocate to make sure that the internal state is deallocated.
//
// If the shader is disposed, Deallocate does nothing.
func (s *Shader) Deallocate() {
	if s.shader == nil {
		return
	}
	s.shader.Deallocate()
}

var (
	builtinShadersForRead atomic.Pointer[[builtinshader.FilterCount][builtinshader.AddressCount]*Shader]
	builtinShadersM       sync.Mutex
)

func builtinShader(filter builtinshader.Filter, address builtinshader.Address) *Shader {
	if filter < 0 || filter >= builtinshader.FilterCount {
		panic(fmt.Sprintf("ggfx: invalid Filter value %d", filter))
	}
	if address < 0 || address >= builtinshader.AddressCount {
		panic(fmt.Sprintf("ggfx: invalid Address value %d", address))
	}
	if read := builtinShadersForRead.Load(); read != nil {
		if s := (*read)[filter][address]; s != nil {
			return s
		}
	}

	builtinShadersM.Lock()
	defer builtinShadersM.Unlock()

	// Double check in case another goroutine already created a shader.
	if read := builtinShadersForRead.Load(); read != nil {
		if s := (*read)[filter][address]; s != nil {
			return s
		}
	}

	var shader *Shader
	if address == builtinshader.AddressUnsafe && (filter == builtinshader.FilterNearest || filter == builtinshader.FilterLinear) {
		switch filter {
		case builtinshader.FilterNearest:
			shader = &Shader{shader: atlas.NearestFilterShader()}
		case builtinshader.FilterLinear:
			shader = &Shader{shader: atlas.LinearFilterShader()}
		}
	} else {
		var name string
		switch filter {
		case builtinshader.FilterNearest:
			name = "nearest"
		case builtinshader.FilterLinear:
			name = "linear"
		case builtinshader.FilterPixelated:
			name = "pixelated"
		}
		switch address {
		case builtinshader.AddressClampToZero:
			name += "-clamptozero"
		case builtinshader.AddressRepeat:
			name += "-repeat"
		}
		s, err := newShader(builtinshader.ShaderSource(filter, address), name)
		if err != nil {
			panic(fmt.Sprintf("ggfx: NewShader for a built-in shader failed: %v", err))
		}
		shader = s
	}

	var shaders [builtinshader.FilterCount][builtinshader.AddressCount]*Shader
	if ptr := builtinShadersForRead.Load(); ptr != nil {
		shaders = *ptr
	}
	shaders[filter][address] = shader
	builtinShadersForRead.Store(&shaders)
	return shader
}
