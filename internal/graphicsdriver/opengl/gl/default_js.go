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

package gl

import (
	"fmt"
	"syscall/js"
)

type defaultContext struct {
	fnActiveTexture           js.Value
	fnAttachShader            js.Value
	fnBindBuffer              js.Value
	fnBindBufferBase          js.Value
	fnBindBufferRange         js.Value
	fnGetUniformBlockIndex    js.Value
	fnUniformBlockBinding     js.Value
	fnBindFramebuffer         js.Value
	fnBindTexture             js.Value
	fnBindVertexArray         js.Value
	fnBlendEquationSeparate   js.Value
	fnBlendFuncSeparate       js.Value
	fnBlitFramebuffer         js.Value
	fnBufferData              js.Value
	fnBufferSubData           js.Value
	fnCheckFramebufferStatus  js.Value
	fnClear                   js.Value
	fnClearDepth              js.Value
	fnCompileShader           js.Value
	fnCreateBuffer            js.Value
	fnCreateFramebuffer       js.Value
	fnCreateProgram           js.Value
	fnCreateShader            js.Value
	fnCreateTexture           js.Value
	fnCreateVertexArray       js.Value
	fnCullFace                js.Value
	fnDeleteBuffer            js.Value
	fnDeleteFramebuffer       js.Value
	fnDeleteProgram           js.Value
	fnDeleteShader            js.Value
	fnDeleteSync              js.Value
	fnDeleteTexture           js.Value
	fnDeleteVertexArray       js.Value
	fnDepthFunc               js.Value
	fnDepthMask               js.Value
	fnDisable                 js.Value
	fnDrawElements            js.Value
	fnEnable                  js.Value
	fnEnableVertexAttribArray js.Value
	fnFenceSync               js.Value
	fnFinish                  js.Value
	fnFramebufferTexture2D    js.Value
	fnFrontFace               js.Value
	fnFlush                   js.Value
	fnGetError                js.Value
	fnGetExtension            js.Value
	fnGetParameter            js.Value
	fnGetProgramInfoLog       js.Value
	fnGetProgramParameter     js.Value
	fnGetShaderInfoLog        js.Value
	fnGetUniformLocation      js.Value
	fnIsBuffer                js.Value
	fnIsProgram               js.Value
	fnIsVertexArray           js.Value
	fnLinkProgram             js.Value
	fnPixelStorei             js.Value
	fnReadPixels              js.Value
	fnScissor                 js.Value
	fnShaderSource            js.Value
	fnTexImage2D              js.Value
	fnTexSubImage2D           js.Value
	fnTexParameteri           js.Value
	fnUniform1i               js.Value
	fnUseProgram              js.Value
	fnVertexAttribPointer     js.Value
	fnViewport                js.Value
	fnWaitSync                js.Value

	buffers      values
	framebuffers values
	programs     values
	shaders      values
	syncs        values
	textures     values
	vertexArrays values

	// uniformLocations maps a location ID to a WebGLUniformLocation.
	uniformLocations map[int32]js.Value

	// programUniformLocations maps a program ID to the location IDs the program owns.
	programUniformLocations map[uint32][]int32

	lastUniformLocationID int32

	tmpBuf tmpArrayBufferState
}

type values struct {
	idToValue map[uint32]js.Value
	lastID    uint32
}

func (v *values) create(value js.Value) uint32 {
	if value.IsNull() || value.IsUndefined() {
		return 0
	}
	v.lastID++
	id := v.lastID
	if v.idToValue == nil {
		v.idToValue = map[uint32]js.Value{}
	}
	v.idToValue[id] = value
	return id
}

func (v *values) get(id uint32) js.Value {
	return v.idToValue[id]
}

func (v *values) getID(value js.Value) (uint32, bool) {
	if value.IsNull() || value.IsUndefined() {
		return 0, false
	}
	for id, v := range v.idToValue {
		if v.Equal(value) {
			return id, true
		}
	}
	return 0, false
}

func (v *values) delete(id uint32) {
	delete(v.idToValue, id)
}

func NewDefaultContext(v js.Value) (Context, error) {
	// Passing a Go string to the JS world is expensive. This causes conversion to UTF-16 (#1438).
	// In order to reduce the cost when calling functions, create the function objects by bind and use them.
	g := &defaultContext{
		fnActiveTexture:           v.Get("activeTexture").Call("bind", v),
		fnAttachShader:            v.Get("attachShader").Call("bind", v),
		fnBindBuffer:              v.Get("bindBuffer").Call("bind", v),
		fnBindBufferBase:          v.Get("bindBufferBase").Call("bind", v),
		fnBindBufferRange:         v.Get("bindBufferRange").Call("bind", v),
		fnGetUniformBlockIndex:    v.Get("getUniformBlockIndex").Call("bind", v),
		fnUniformBlockBinding:     v.Get("uniformBlockBinding").Call("bind", v),
		fnBindFramebuffer:         v.Get("bindFramebuffer").Call("bind", v),
		fnBindTexture:             v.Get("bindTexture").Call("bind", v),
		fnBindVertexArray:         v.Get("bindVertexArray").Call("bind", v),
		fnBlendEquationSeparate:   v.Get("blendEquationSeparate").Call("bind", v),
		fnBlendFuncSeparate:       v.Get("blendFuncSeparate").Call("bind", v),
		fnBlitFramebuffer:         v.Get("blitFramebuffer").Call("bind", v),
		fnBufferData:              v.Get("bufferData").Call("bind", v),
		fnBufferSubData:           v.Get("bufferSubData").Call("bind", v),
		fnCheckFramebufferStatus:  v.Get("checkFramebufferStatus").Call("bind", v),
		fnClear:                   v.Get("clear").Call("bind", v),
		fnClearDepth:              v.Get("clearDepth").Call("bind", v),
		fnCompileShader:           v.Get("compileShader").Call("bind", v),
		fnCreateBuffer:            v.Get("createBuffer").Call("bind", v),
		fnCreateFramebuffer:       v.Get("createFramebuffer").Call("bind", v),
		fnCreateProgram:           v.Get("createProgram").Call("bind", v),
		fnCreateShader:            v.Get("createShader").Call("bind", v),
		fnCreateTexture:           v.Get("createTexture").Call("bind", v),
		fnCreateVertexArray:       v.Get("createVertexArray").Call("bind", v),
		fnCullFace:                v.Get("cullFace").Call("bind", v),
		fnDeleteBuffer:            v.Get("deleteBuffer").Call("bind", v),
		fnDeleteFramebuffer:       v.Get("deleteFramebuffer").Call("bind", v),
		fnDeleteProgram:           v.Get("deleteProgram").Call("bind", v),
		fnDeleteShader:            v.Get("deleteShader").Call("bind", v),
		fnDeleteSync:              v.Get("deleteSync").Call("bind", v),
		fnDeleteTexture:           v.Get("deleteTexture").Call("bind", v),
		fnDeleteVertexArray:       v.Get("deleteVertexArray").Call("bind", v),
		fnDepthFunc:               v.Get("depthFunc").Call("bind", v),
		fnDepthMask:               v.Get("depthMask").Call("bind", v),
		fnDisable:                 v.Get("disable").Call("bind", v),
		fnDrawElements:            v.Get("drawElements").Call("bind", v),
		fnEnable:                  v.Get("enable").Call("bind", v),
		fnEnableVertexAttribArray: v.Get("enableVertexAttribArray").Call("bind", v),
		fnFenceSync:               v.Get("fenceSync").Call("bind", v),
		fnFinish:                  v.Get("finish").Call("bind", v),
		fnFramebufferTexture2D:    v.Get("framebufferTexture2D").Call("bind", v),
		fnFrontFace:               v.Get("frontFace").Call("bind", v),
		fnFlush:                   v.Get("flush").Call("bind", v),
		fnGetError:                v.Get("getError").Call("bind", v),
		fnGetExtension:            v.Get("getExtension").Call("bind", v),
		fnGetParameter:            v.Get("getParameter").Call("bind", v),
		fnGetProgramInfoLog:       v.Get("getProgramInfoLog").Call("bind", v),
		fnGetProgramParameter:     v.Get("getProgramParameter").Call("bind", v),
		fnGetShaderInfoLog:        v.Get("getShaderInfoLog").Call("bind", v),
		fnGetUniformLocation:      v.Get("getUniformLocation").Call("bind", v),
		fnIsBuffer:                v.Get("isBuffer").Call("bind", v),
		fnIsProgram:               v.Get("isProgram").Call("bind", v),
		fnIsVertexArray:           v.Get("isVertexArray").Call("bind", v),
		fnLinkProgram:             v.Get("linkProgram").Call("bind", v),
		fnPixelStorei:             v.Get("pixelStorei").Call("bind", v),
		fnReadPixels:              v.Get("readPixels").Call("bind", v),
		fnScissor:                 v.Get("scissor").Call("bind", v),
		fnShaderSource:            v.Get("shaderSource").Call("bind", v),
		fnTexImage2D:              v.Get("texImage2D").Call("bind", v),
		fnTexSubImage2D:           v.Get("texSubImage2D").Call("bind", v),
		fnTexParameteri:           v.Get("texParameteri").Call("bind", v),
		fnUniform1i:               v.Get("uniform1i").Call("bind", v),
		fnUseProgram:              v.Get("useProgram").Call("bind", v),
		fnVertexAttribPointer:     v.Get("vertexAttribPointer").Call("bind", v),
		fnViewport:                v.Get("viewport").Call("bind", v),
		fnWaitSync:                v.Get("waitSync").Call("bind", v),
	}

	return g, nil
}

func (c *defaultContext) getUniformLocation(location int32) js.Value {
	return c.uniformLocations[location]
}

func (c *defaultContext) LoadFunctions() error {
	return nil
}

// Trim shrinks or releases the context's temporary JS ArrayBuffer scratch.
func (c *defaultContext) Trim() {
	c.tmpBuf.trim()
}

// Close releases the context's temporary JS ArrayBuffer scratch.
func (c *defaultContext) Close() {
	c.tmpBuf.release()
}

func (c *defaultContext) IsES() bool {
	// WebGL is compatible with GLES.
	return true
}

func (c *defaultContext) ActiveTexture(texture uint32) {
	c.fnActiveTexture.Invoke(texture)
}

func (c *defaultContext) AttachShader(program uint32, shader uint32) {
	c.fnAttachShader.Invoke(c.programs.get(program), c.shaders.get(shader))
}

func (c *defaultContext) BindBuffer(target uint32, buffer uint32) {
	c.fnBindBuffer.Invoke(target, c.buffers.get(buffer))
}

func (c *defaultContext) BindBufferBase(target uint32, index uint32, buffer uint32) {
	c.fnBindBufferBase.Invoke(target, index, c.buffers.get(buffer))
}

func (c *defaultContext) BindBufferRange(target uint32, index uint32, buffer uint32, offset int, size int) {
	c.fnBindBufferRange.Invoke(target, index, c.buffers.get(buffer), offset, size)
}

func (c *defaultContext) GetUniformBlockIndex(program uint32, name string) uint32 {
	return uint32(c.fnGetUniformBlockIndex.Invoke(c.programs.get(program), name).Int())
}

func (c *defaultContext) UniformBlockBinding(program uint32, index uint32, binding uint32) {
	c.fnUniformBlockBinding.Invoke(c.programs.get(program), index, binding)
}

func (c *defaultContext) BindFramebuffer(target uint32, framebuffer uint32) {
	c.fnBindFramebuffer.Invoke(target, c.framebuffers.get(framebuffer))
}

func (c *defaultContext) BindTexture(target uint32, texture uint32) {
	c.fnBindTexture.Invoke(target, c.textures.get(texture))
}

func (c *defaultContext) BindVertexArray(array uint32) {
	c.fnBindVertexArray.Invoke(c.vertexArrays.get(array))
}

func (c *defaultContext) BlendEquationSeparate(modeRGB uint32, modeAlpha uint32) {
	c.fnBlendEquationSeparate.Invoke(modeRGB, modeAlpha)
}

func (c *defaultContext) BlendFuncSeparate(srcRGB uint32, dstRGB uint32, srcAlpha uint32, dstAlpha uint32) {
	c.fnBlendFuncSeparate.Invoke(srcRGB, dstRGB, srcAlpha, dstAlpha)
}

func (c *defaultContext) BlitFramebuffer(srcX0, srcY0, srcX1, srcY1, dstX0, dstY0, dstX1, dstY1 int32, mask uint32, filter uint32) {
	c.fnBlitFramebuffer.Invoke(srcX0, srcY0, srcX1, srcY1, dstX0, dstY0, dstX1, dstY1, mask, filter)
}

func (c *defaultContext) BufferInit(target uint32, size int, usage uint32) {
	c.fnBufferData.Invoke(target, size, usage)
}

func (c *defaultContext) BufferSubData(target uint32, offset int, data []byte) {
	l := len(data)
	arr := tmpUint8ArrayFromSlice(&c.tmpBuf, l, data)
	c.fnBufferSubData.Invoke(target, offset, arr, 0, l)
}

func (c *defaultContext) CheckFramebufferStatus(target uint32) uint32 {
	return uint32(c.fnCheckFramebufferStatus.Invoke(target).Int())
}

func (c *defaultContext) Clear(mask uint32) {
	c.fnClear.Invoke(mask)
}

func (c *defaultContext) ClearDepthf(d float32) {
	c.fnClearDepth.Invoke(d)
}

func (c *defaultContext) CullFace(mode uint32) {
	c.fnCullFace.Invoke(mode)
}

func (c *defaultContext) DepthFunc(fn uint32) {
	c.fnDepthFunc.Invoke(fn)
}

func (c *defaultContext) DepthMask(flag bool) {
	c.fnDepthMask.Invoke(flag)
}

func (c *defaultContext) Disable(cap uint32) {
	c.fnDisable.Invoke(cap)
}

func (c *defaultContext) FrontFace(mode uint32) {
	c.fnFrontFace.Invoke(mode)
}

func (c *defaultContext) CompileShader(shader uint32) {
	c.fnCompileShader.Invoke(c.shaders.get(shader))
}

func (c *defaultContext) CreateBuffer() uint32 {
	return c.buffers.create(c.fnCreateBuffer.Invoke())
}

func (c *defaultContext) CreateFramebuffer() uint32 {
	return c.framebuffers.create(c.fnCreateFramebuffer.Invoke())
}

func (c *defaultContext) CreateProgram() uint32 {
	return c.programs.create(c.fnCreateProgram.Invoke())
}

func (c *defaultContext) CreateShader(xtype uint32) uint32 {
	return c.shaders.create(c.fnCreateShader.Invoke(xtype))
}

func (c *defaultContext) CreateTexture() uint32 {
	return c.textures.create(c.fnCreateTexture.Invoke())
}

func (c *defaultContext) CreateVertexArray() uint32 {
	return c.vertexArrays.create(c.fnCreateVertexArray.Invoke())
}

func (c *defaultContext) DeleteBuffer(buffer uint32) {
	// A buffer is already detached from the context after a context loss (at least on Chrome) and
	// must not be deleted, but its ID must be released anyway.
	if v := c.buffers.get(buffer); c.fnIsBuffer.Invoke(v).Bool() {
		c.fnDeleteBuffer.Invoke(v)
	}
	c.buffers.delete(buffer)
}

func (c *defaultContext) DeleteFramebuffer(framebuffer uint32) {
	c.fnDeleteFramebuffer.Invoke(c.framebuffers.get(framebuffer))
	c.framebuffers.delete(framebuffer)
}

func (c *defaultContext) DeleteProgram(program uint32) {
	// A program is no longer valid after a context loss and must not be deleted, but its ID and
	// the IDs of its uniform locations must be released anyway.
	if v := c.programs.get(program); c.fnIsProgram.Invoke(v).Bool() {
		c.fnDeleteProgram.Invoke(v)
	}
	c.programs.delete(program)
	for _, id := range c.programUniformLocations[program] {
		delete(c.uniformLocations, id)
	}
	delete(c.programUniformLocations, program)
}

func (c *defaultContext) DeleteShader(shader uint32) {
	c.fnDeleteShader.Invoke(c.shaders.get(shader))
	c.shaders.delete(shader)
}

func (c *defaultContext) DeleteSync(sync uintptr) {
	if sync == 0 {
		return
	}
	id := uint32(sync)
	c.fnDeleteSync.Invoke(c.syncs.get(id))
	c.syncs.delete(id)
}

func (c *defaultContext) DeleteTexture(texture uint32) {
	c.fnDeleteTexture.Invoke(c.textures.get(texture))
	c.textures.delete(texture)
}

func (c *defaultContext) DeleteVertexArray(array uint32) {
	// A vertex array is already detached from the context after a context loss and must not be
	// deleted, but its ID must be released anyway.
	if v := c.vertexArrays.get(array); c.fnIsVertexArray.Invoke(v).Bool() {
		c.fnDeleteVertexArray.Invoke(v)
	}
	c.vertexArrays.delete(array)
}

func (c *defaultContext) DrawElements(mode uint32, count int32, xtype uint32, offset int) {
	c.fnDrawElements.Invoke(mode, count, xtype, offset)
}

func (c *defaultContext) Enable(cap uint32) {
	c.fnEnable.Invoke(cap)
}

func (c *defaultContext) EnableVertexAttribArray(index uint32) {
	c.fnEnableVertexAttribArray.Invoke(index)
}

func (c *defaultContext) FenceSync(condition uint32, flags uint32) uintptr {
	sync := c.fnFenceSync.Invoke(condition, flags)
	if sync.IsNull() || sync.IsUndefined() {
		return 0
	}
	return uintptr(c.syncs.create(sync))
}

func (c *defaultContext) Finish() {
	c.fnFinish.Invoke()
}

func (c *defaultContext) Flush() {
	c.fnFlush.Invoke()
}

func (c *defaultContext) FramebufferTexture2D(target uint32, attachment uint32, textarget uint32, texture uint32, level int32) {
	c.fnFramebufferTexture2D.Invoke(target, attachment, textarget, c.textures.get(texture), level)
}

func (c *defaultContext) GetError() uint32 {
	return uint32(c.fnGetError.Invoke().Int())
}

func (c *defaultContext) GetExtension(name string) any {
	ext := c.fnGetExtension.Invoke(name)
	if ext.IsNull() || ext.IsUndefined() {
		return nil
	}
	return ext
}

func (c *defaultContext) GetInteger(pname uint32) int {
	ret := c.fnGetParameter.Invoke(pname)
	switch pname {
	case FRAMEBUFFER_BINDING:
		id, ok := c.framebuffers.getID(ret)
		if !ok {
			return 0
		}
		return int(id)
	case MAX_TEXTURE_SIZE:
		if ret.Type() != js.TypeNumber {
			return 0
		}
		return ret.Int()
	case UNIFORM_BUFFER_OFFSET_ALIGNMENT:
		if ret.Type() != js.TypeNumber {
			return 256
		}
		return ret.Int()
	default:
		panic(fmt.Sprintf("gl: unexpected pname at GetInteger: %d", pname))
	}
}

func (c *defaultContext) GetProgramInfoLog(program uint32) string {
	return c.fnGetProgramInfoLog.Invoke(c.programs.get(program)).String()
}

func (c *defaultContext) GetProgrami(program uint32, pname uint32) int {
	v := c.fnGetProgramParameter.Invoke(c.programs.get(program), pname)
	switch v.Type() {
	case js.TypeNumber:
		return v.Int()
	case js.TypeBoolean:
		if v.Bool() {
			return TRUE
		}
		return FALSE
	case js.TypeNull, js.TypeUndefined:
		// WebGL returns null on context loss.
		return FALSE
	default:
		panic(fmt.Sprintf("gl: unexpected return type at GetProgrami: %v", v))
	}
}

func (c *defaultContext) GetShaderInfoLog(shader uint32) string {
	return c.fnGetShaderInfoLog.Invoke(c.shaders.get(shader)).String()
}

func (c *defaultContext) GetUniformLocation(program uint32, name string) int32 {
	location := c.fnGetUniformLocation.Invoke(c.programs.get(program), name)
	if location.IsNull() || location.IsUndefined() {
		return -1
	}

	// A location ID must be unique in the whole context, not only in the program, as Uniform*
	// functions take a location ID without a program.
	c.lastUniformLocationID++
	id := c.lastUniformLocationID

	if c.uniformLocations == nil {
		c.uniformLocations = map[int32]js.Value{}
	}
	c.uniformLocations[id] = location
	if c.programUniformLocations == nil {
		c.programUniformLocations = map[uint32][]int32{}
	}
	c.programUniformLocations[program] = append(c.programUniformLocations[program], id)
	return id
}

func (c *defaultContext) LinkProgram(program uint32) {
	c.fnLinkProgram.Invoke(c.programs.get(program))
}

func (c *defaultContext) PixelStorei(pname uint32, param int32) {
	c.fnPixelStorei.Invoke(pname, param)
}

func (c *defaultContext) ReadPixels(dst []byte, x int32, y int32, width int32, height int32, format uint32, xtype uint32) {
	if dst == nil {
		c.fnReadPixels.Invoke(x, y, width, height, format, xtype, 0)
		return
	}
	p := tmpUint8ArrayFromSlice[uint8](&c.tmpBuf, len(dst), nil)
	c.fnReadPixels.Invoke(x, y, width, height, format, xtype, p)
	js.CopyBytesToGo(dst, p)
}

func (c *defaultContext) Scissor(x, y, width, height int32) {
	c.fnScissor.Invoke(x, y, width, height)
}

func (c *defaultContext) ShaderSource(shader uint32, xstring string) {
	c.fnShaderSource.Invoke(c.shaders.get(shader), xstring)
}

func (c *defaultContext) TexImage2D(target uint32, level int32, internalformat int32, width int32, height int32, format uint32, xtype uint32, pixels []byte) {
	if pixels != nil {
		panic("gl: TexImage2D with non-nil pixels is not implemented")
	}
	c.fnTexImage2D.Invoke(target, level, internalformat, width, height, 0, format, xtype, nil)
}

func (c *defaultContext) TexParameteri(target uint32, pname uint32, param int32) {
	c.fnTexParameteri.Invoke(target, pname, param)
}

func (c *defaultContext) TexSubImage2D(target uint32, level int32, xoffset int32, yoffset int32, width int32, height int32, format uint32, xtype uint32, pixels []byte) {
	arr := tmpUint8ArrayFromSlice(&c.tmpBuf, len(pixels), pixels)
	// void texSubImage2D(GLenum target, GLint level, GLint xoffset, GLint yoffset,
	//                    GLsizei width, GLsizei height,
	//                    GLenum format, GLenum type, ArrayBufferView pixels, srcOffset);
	c.fnTexSubImage2D.Invoke(target, level, xoffset, yoffset, width, height, format, xtype, arr, 0)
}

func (c *defaultContext) Uniform1i(location int32, v0 int32) {
	l := c.getUniformLocation(location)
	c.fnUniform1i.Invoke(l, v0)
}

func (c *defaultContext) UseProgram(program uint32) {
	c.fnUseProgram.Invoke(c.programs.get(program))
}

func (c *defaultContext) VertexAttribPointer(index uint32, size int32, xtype uint32, normalized bool, stride int32, offset int) {
	c.fnVertexAttribPointer.Invoke(index, size, xtype, normalized, stride, offset)
}

func (c *defaultContext) Viewport(x int32, y int32, width int32, height int32) {
	c.fnViewport.Invoke(x, y, width, height)
}

func (c *defaultContext) WaitSync(sync uintptr, flags uint32, timeout uint64) {
	if sync == 0 {
		return
	}
	// WebGL2 defines TIMEOUT_IGNORED as -1 (GLint64).
	t := int64(timeout)
	c.fnWaitSync.Invoke(c.syncs.get(uint32(sync)), flags, t)
}
