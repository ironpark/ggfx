// Copyright 2014 Hajime Hoshi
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

//go:build !playstation5

package opengl

import (
	"runtime"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	floatSizeInBytes      = 4
	minUniformBufferBytes = 64 << 10
	maxUniformBufferBytes = 4 << 20
)

// enableVertexAttributes starts using the array buffer, laid out as
// graphicsdriver.VertexAttributeSizes says: attribute i at location i, as the shaders'
// layout(location) qualifiers say. GL_MAX_VERTEX_ATTRIBS is at least 16.
func enableVertexAttributes(context *context) {
	const stride = floatSizeInBytes * graphics.VertexFloatCount
	for i := range graphicsdriver.VertexAttributeSizes {
		context.ctx.EnableVertexAttribArray(uint32(i))
	}
	var offset int
	for i, n := range graphicsdriver.VertexAttributeSizes {
		context.ctx.VertexAttribPointer(uint32(i), int32(n), gl.FLOAT, false, stride, offset)
		offset += floatSizeInBytes * n
	}
}

type openGLState struct {
	vertexArray uint32

	// arrayBuffer is OpenGL's array buffer (vertices data).
	arrayBuffer buffer

	arrayBufferSizeInBytes int

	// elementArrayBuffer is OpenGL's element array buffer (indices data).
	elementArrayBuffer buffer

	elementArrayBufferSizeInBytes int

	// arrayBufferUse and elementArrayBufferUse track the bytes the batches of recent frames sent,
	// so that the buffers give back the room a large batch took.
	arrayBufferUse        recent.Peak
	elementArrayBufferUse recent.Peak

	// uniformBuffer is a streaming ring UBO holding both internal and user uniform blocks,
	// bound at graphicsdriver.GLInternalUniformBlockBinding and
	// graphicsdriver.GLUserUniformBlockBinding via BindBufferRange at aligned offsets.
	uniformBuffer            buffer
	uniformBufferSizeInBytes int
	uniformBufferOffset      int
	uniformBufferFrameBytes  int
	uniformBufferFrameReset  bool
	uniformBufferUse         recent.Peak
	// uniformVersions are the versions of the blocks currently bound at the binding points,
	// 0 when unknown or invalidated by a ring reset/wraparound.
	uniformVersions [2]uint64

	// boundUniformBuffer is the buffer bound at the generic GL_UNIFORM_BUFFER target, which
	// BufferSubData writes. Zero is unknown.
	boundUniformBuffer buffer

	// vertexShaders are the shared vertex shaders by texture count.
	vertexShaders map[int]*vertexShader

	lastProgram program
}

// reset resets or initializes the OpenGL state.
func (s *openGLState) reset(context *context) error {
	if err := context.reset(); err != nil {
		return err
	}

	s.lastProgram = 0
	context.ctx.UseProgram(0)
	s.resetLastUniforms()

	// Delete cached shared vertex shaders before dropping the map. On live contexts
	// glDeleteShader defers freeing shaders still attached to live programs; on WebGL context loss
	// deleteShader is a no-op while DeleteShader reclaims the JS object-map entry.
	for _, vs := range s.vertexShaders {
		if vs != nil && vs.shader != 0 {
			context.ctx.DeleteShader(uint32(vs.shader))
			vs.shader = 0
		}
	}
	s.vertexShaders = nil

	if s.arrayBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.arrayBuffer))
	}
	if s.elementArrayBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.elementArrayBuffer))
	}
	if s.vertexArray != 0 {
		context.ctx.DeleteVertexArray(s.vertexArray)
	}
	if s.uniformBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.uniformBuffer))
	}

	s.arrayBuffer = 0
	s.arrayBufferSizeInBytes = 0
	s.elementArrayBuffer = 0
	s.elementArrayBufferSizeInBytes = 0
	s.vertexArray = 0
	s.uniformBuffer = 0
	s.uniformBufferSizeInBytes = 0
	s.uniformBufferOffset = 0
	s.uniformBufferFrameBytes = 0
	s.uniformBufferFrameReset = false

	return nil
}

// trimBuffers deletes idle dynamic VBO, IBO, and UBO storage so they are recreated at the size
// future frames need. The VAO and shared vertex shaders are kept for reuse.
func (s *openGLState) trimBuffers(context *context) {
	if s.arrayBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.arrayBuffer))
		s.arrayBuffer = 0
		s.arrayBufferSizeInBytes = 0
	}
	s.arrayBufferUse = recent.Peak{}

	if s.elementArrayBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.elementArrayBuffer))
		s.elementArrayBuffer = 0
		s.elementArrayBufferSizeInBytes = 0
	}
	s.elementArrayBufferUse = recent.Peak{}

	if s.uniformBuffer != 0 {
		context.ctx.DeleteBuffer(uint32(s.uniformBuffer))
		s.uniformBuffer = 0
		s.uniformBufferSizeInBytes = 0
	}
	s.uniformBufferOffset = 0
	s.uniformBufferFrameBytes = 0
	s.uniformBufferFrameReset = false
	s.uniformBufferUse = recent.Peak{}
	s.resetLastUniforms()
}

// close deletes all GL objects owned by openGLState on the current drawing context.
func (s *openGLState) close(context *context) {
	s.lastProgram = 0
	context.ctx.UseProgram(0)
	for k, vs := range s.vertexShaders {
		if vs != nil && vs.shader != 0 {
			context.ctx.DeleteShader(uint32(vs.shader))
			vs.shader = 0
		}
		delete(s.vertexShaders, k)
	}
	s.vertexShaders = nil

	s.trimBuffers(context)

	if s.vertexArray != 0 {
		context.ctx.DeleteVertexArray(s.vertexArray)
		s.vertexArray = 0
	}
}

// orphanBuffers reports whether dynamic buffers (vertex, index, and uniform) are orphaned, given
// new storage of the same size, before they are written. Writing a buffer the GPU may still read
// from a previous draw otherwise waits for that draw. WebGL has no such wait to avoid, and would
// clear the new storage.
const orphanBuffers = runtime.GOOS != "js"

func (s *openGLState) setVertices(context *context, vertices []float32, indices []uint32) {
	if s.vertexArray == 0 {
		s.vertexArray = context.ctx.CreateVertexArray()
	}
	context.ctx.BindVertexArray(s.vertexArray)

	size := len(vertices) * int(unsafe.Sizeof(vertices[0]))
	if c := s.arrayBufferUse.Capacity(s.arrayBufferSizeInBytes, size, graphicsdriver.MinVertexBufferBytes); s.arrayBuffer == 0 || c != s.arrayBufferSizeInBytes {
		if s.arrayBuffer != 0 {
			context.ctx.DeleteBuffer(uint32(s.arrayBuffer))
		}

		// newArrayBuffer calls BindBuffer.
		s.arrayBuffer = context.newArrayBuffer(c)
		s.arrayBufferSizeInBytes = c

		// Reenable the array buffer layout explicitly after resetting the array buffer.
		enableVertexAttributes(context)
	} else if orphanBuffers {
		context.ctx.BufferInit(gl.ARRAY_BUFFER, s.arrayBufferSizeInBytes, gl.DYNAMIC_DRAW)
	}

	size = len(indices) * int(unsafe.Sizeof(indices[0]))
	if c := s.elementArrayBufferUse.Capacity(s.elementArrayBufferSizeInBytes, size, graphicsdriver.MinVertexBufferBytes); s.elementArrayBuffer == 0 || c != s.elementArrayBufferSizeInBytes {
		if s.elementArrayBuffer != 0 {
			context.ctx.DeleteBuffer(uint32(s.elementArrayBuffer))
		}

		// newElementArrayBuffer calls BindBuffer.
		s.elementArrayBuffer = context.newElementArrayBuffer(c)
		s.elementArrayBufferSizeInBytes = c
	} else if orphanBuffers {
		context.ctx.BufferInit(gl.ELEMENT_ARRAY_BUFFER, s.elementArrayBufferSizeInBytes, gl.DYNAMIC_DRAW)
	}

	// Note that the vertices and the indices passed to BufferSubData is not under GC management in the gl package.
	if len(vertices) > 0 {
		vs := unsafe.Slice((*byte)(unsafe.Pointer(&vertices[0])), len(vertices)*int(unsafe.Sizeof(float32(0))))
		context.ctx.BufferSubData(gl.ARRAY_BUFFER, 0, vs)
	}
	if len(indices) > 0 {
		is := unsafe.Slice((*byte)(unsafe.Pointer(&indices[0])), len(indices)*int(unsafe.Sizeof(uint32(0))))
		context.ctx.BufferSubData(gl.ELEMENT_ARRAY_BUFFER, 0, is)
	}
}

func (s *openGLState) resetLastUniforms() {
	s.uniformVersions = [2]uint64{}
	s.boundUniformBuffer = 0
}

func (s *openGLState) endUniformFrame() {
	if s.uniformBufferFrameBytes > 0 {
		s.uniformBufferUse.ObserveNow(min(s.uniformBufferFrameBytes, maxUniformBufferBytes))
		s.uniformBufferFrameBytes = 0
	}
	if s.uniformBuffer != 0 {
		s.uniformBufferFrameReset = true
	}
}

func alignUp(n, align int) int {
	if align <= 1 {
		return n
	}
	if align&(align-1) == 0 {
		return (n + align - 1) &^ (align - 1)
	}
	return ((n + align - 1) / align) * align
}

// setUniforms uploads changed uniform blocks into a streaming ring UBO at aligned offsets and binds
// each changed block with BindBufferRange. A block whose version matches what is currently bound
// stays valid until the ring resets at a frame boundary or wraps around.
func (s *openGLState) setUniforms(context *context, uniforms []uint32, versions graphicsdriver.UniformVersions) {
	blocks := [2][]uint32{uniforms[:graphics.PreservedUniformDwordCount], uniforms[graphics.PreservedUniformDwordCount:]}
	blockVersions := [2]uint64{versions.Internal, versions.User}
	bindings := [2]uint32{graphicsdriver.GLInternalUniformBlockBinding, graphicsdriver.GLUserUniformBlockBinding}

	var dirty [2]bool
	anyDirty := false
	for i, block := range blocks {
		if len(block) == 0 {
			continue
		}
		if s.uniformBuffer == 0 || blockVersions[i] == 0 || s.uniformVersions[i] != blockVersions[i] {
			dirty[i] = true
			anyDirty = true
		}
	}
	if !anyDirty {
		// This draw reads the previously bound range in the current frame; do not jump back to
		// offset 0 on a subsequent dirty draw of the same frame.
		s.uniformBufferFrameReset = false
		return
	}

	align := context.uniformBufferOffsetAlignment
	if align <= 0 {
		align = 256
	}

	var allNeed, dirtyNeed int
	for i, block := range blocks {
		if len(block) == 0 {
			continue
		}
		alignedSize := alignUp(len(block)*int(unsafe.Sizeof(block[0])), align)
		allNeed += alignedSize
		if dirty[i] {
			dirtyNeed += alignedSize
		}
	}

	switch {
	case s.uniformBuffer == 0:
		for i, block := range blocks {
			dirty[i] = len(block) > 0
		}
		s.uniformBufferFrameReset = false
		s.uniformBufferFrameBytes = allNeed
		desired := s.uniformBufferUse.Capacity(0, min(allNeed, maxUniformBufferBytes), minUniformBufferBytes)
		if desired < allNeed {
			desired = recent.NextPowerOf2(allNeed)
		}
		s.uniformBuffer = context.newUniformBuffer(desired)
		if s.uniformBuffer == 0 {
			s.uniformBufferSizeInBytes = 0
			return
		}
		s.uniformBufferSizeInBytes = desired
		s.uniformBufferOffset = 0
		s.boundUniformBuffer = s.uniformBuffer
		s.uniformVersions = [2]uint64{}

	case s.uniformBufferFrameReset:
		// New frame: reset ring to offset 0, resize via recent.Peak if needed, or orphan once.
		// Because the ring's prior offsets are invalidated, re-upload all non-empty blocks.
		for i, block := range blocks {
			dirty[i] = len(block) > 0
		}
		s.uniformBufferFrameReset = false
		s.uniformBufferFrameBytes = allNeed
		desired := s.uniformBufferUse.Capacity(s.uniformBufferSizeInBytes, min(allNeed, maxUniformBufferBytes), minUniformBufferBytes)
		if desired < allNeed {
			desired = recent.NextPowerOf2(allNeed)
		}
		if desired != s.uniformBufferSizeInBytes {
			context.ctx.DeleteBuffer(uint32(s.uniformBuffer))
			s.uniformBuffer = context.newUniformBuffer(desired)
			if s.uniformBuffer == 0 {
				s.uniformBufferSizeInBytes = 0
				s.uniformBufferOffset = 0
				s.boundUniformBuffer = 0
				s.uniformVersions = [2]uint64{}
				return
			}
			s.uniformBufferSizeInBytes = desired
			s.boundUniformBuffer = s.uniformBuffer
		} else if orphanBuffers {
			if s.boundUniformBuffer != s.uniformBuffer {
				context.ctx.BindBuffer(gl.UNIFORM_BUFFER, uint32(s.uniformBuffer))
				s.boundUniformBuffer = s.uniformBuffer
			}
			context.ctx.BufferInit(gl.UNIFORM_BUFFER, s.uniformBufferSizeInBytes, gl.DYNAMIC_DRAW)
		}
		s.uniformBufferOffset = 0
		s.uniformVersions = [2]uint64{}

	case s.uniformBufferOffset+dirtyNeed > s.uniformBufferSizeInBytes:
		// Ring overflow mid-frame: grow up to maxUniformBufferBytes or orphan and wrap to 0.
		// Invalidate cached versions so every non-empty block is re-bound in the new ring pass
		// (also satisfying NVIDIA drivers that require rebinding after orphaning).
		for i, block := range blocks {
			dirty[i] = len(block) > 0
		}
		s.uniformBufferFrameBytes += allNeed
		obs := min(s.uniformBufferFrameBytes, maxUniformBufferBytes)
		if obs < allNeed {
			obs = allNeed
		}
		desired := s.uniformBufferUse.Capacity(s.uniformBufferSizeInBytes, obs, minUniformBufferBytes)
		if desired < allNeed {
			desired = recent.NextPowerOf2(allNeed)
		}
		if desired != s.uniformBufferSizeInBytes {
			context.ctx.DeleteBuffer(uint32(s.uniformBuffer))
			s.uniformBuffer = context.newUniformBuffer(desired)
			if s.uniformBuffer == 0 {
				s.uniformBufferSizeInBytes = 0
				s.uniformBufferOffset = 0
				s.boundUniformBuffer = 0
				s.uniformVersions = [2]uint64{}
				return
			}
			s.uniformBufferSizeInBytes = desired
			s.boundUniformBuffer = s.uniformBuffer
		} else if orphanBuffers {
			if s.boundUniformBuffer != s.uniformBuffer {
				context.ctx.BindBuffer(gl.UNIFORM_BUFFER, uint32(s.uniformBuffer))
				s.boundUniformBuffer = s.uniformBuffer
			}
			context.ctx.BufferInit(gl.UNIFORM_BUFFER, s.uniformBufferSizeInBytes, gl.DYNAMIC_DRAW)
		}
		s.uniformBufferOffset = 0
		s.uniformVersions = [2]uint64{}

	default:
		s.uniformBufferFrameBytes += dirtyNeed
	}

	if s.boundUniformBuffer != s.uniformBuffer {
		context.ctx.BindBuffer(gl.UNIFORM_BUFFER, uint32(s.uniformBuffer))
		s.boundUniformBuffer = s.uniformBuffer
	}
	for i, block := range blocks {
		if !dirty[i] {
			continue
		}
		size := len(block) * int(unsafe.Sizeof(block[0]))
		offset := s.uniformBufferOffset
		bs := unsafe.Slice((*byte)(unsafe.Pointer(&block[0])), size)
		context.ctx.BufferSubData(gl.UNIFORM_BUFFER, offset, bs)
		// BindBufferRange binds the generic GL_UNIFORM_BUFFER target too.
		context.ctx.BindBufferRange(gl.UNIFORM_BUFFER, bindings[i], uint32(s.uniformBuffer), offset, size)
		s.boundUniformBuffer = s.uniformBuffer
		s.uniformBufferOffset = offset + alignUp(size, align)
		s.uniformVersions[i] = blockVersions[i]
	}
}

type textureVariable struct {
	valid  bool
	native textureNative
}

func (g *Graphics) deleteProgram(p program) {
	// A name of a deleted program can be reused for a new program.
	// Reset lastProgram so that useProgram doesn't skip the state updates for such a new program.
	if g.state.lastProgram == p {
		g.state.lastProgram = 0
	}
	g.context.deleteProgram(p)
}

// useProgram uses the program (programTexture).
func (g *Graphics) useProgram(s *Shader, uniforms []uint32, versions graphicsdriver.UniformVersions, textures [graphics.ShaderSrcImageCount]textureVariable) error {
	if err := s.link(); err != nil {
		return err
	}

	program := s.p
	if g.state.lastProgram != program {
		g.context.ctx.UseProgram(uint32(program))
		g.state.lastProgram = program
	}

	g.state.setUniforms(&g.context, uniforms, versions)

	var idx int
loop:
	for i, t := range textures {
		if !t.valid {
			continue
		}

		// If the texture is already bound, set the texture variable to point to the texture.
		// Rebinding the same texture seems problematic (#1193).
		if s.samplerLocations[i] < 0 {
			continue
		}

		for _, at := range g.activatedTextures {
			if t.native == at.textureNative {
				s.setSamplerUnit(&g.context, i, at.index)
				continue loop
			}
		}

		g.activatedTextures = append(g.activatedTextures, activatedTexture{
			textureNative: t.native,
			index:         idx,
		})
		s.setSamplerUnit(&g.context, i, idx)
		g.context.bindTextureAt(idx, t.native)

		idx++
	}

	for i := range g.activatedTextures {
		g.activatedTextures[i] = activatedTexture{}
	}
	g.activatedTextures = g.activatedTextures[:0]

	return nil
}

// setSamplerUnit points the sampler uniform of the source texture i at the texture unit. The
// program must be in use.
func (s *Shader) setSamplerUnit(context *context, i int, unit int) {
	if s.samplerUnits[i] == int32(unit) {
		return
	}
	context.ctx.Uniform1i(s.samplerLocations[i], int32(unit))
	s.samplerUnits[i] = int32(unit)
}
