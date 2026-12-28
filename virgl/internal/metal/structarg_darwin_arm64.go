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

package metal

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The calls of this file pass a struct, a double, or more arguments than the registers hold. On arm64
// (AAPCS64, as Apple uses it) objc_msgSend takes the receiver in x0, the selector in x1, and the
// arguments as follows.
//
//   - An integer or a pointer goes in the next of x2 to x7, and after them on the stack. Every such
//     argument of these calls has eight bytes, so each one takes one stack word, which is how msgSend
//     lays out its words.
//   - A struct of more than 16 bytes that is not a homogeneous floating-point aggregate goes by
//     reference: the caller copies it and passes the address of the copy as a pointer. MTLViewport (six
//     doubles: more than the four members of an aggregate), MTLScissorRect, MTLOrigin, MTLSize, and
//     MTLRegion are such structs.
//   - A homogeneous aggregate of at most four doubles goes in the floating-point registers, like as
//     many double arguments. MTLClearColor is one: d0 to d3.
//   - A struct of at most 16 bytes of integers goes in one or two integer registers, like as many
//     integer arguments. NSRange takes two, MTLTextureSwizzleChannels one. On the stack, the four bytes
//     of MTLTextureSwizzleChannels are the low bytes of a word.
//   - A double goes in d0.
//
// msgSend lets a pointer argument escape, so a struct on the stack would move to the heap on every
// call. The copies come from a pool instead. The callee owns the copy only until it returns, so the copy
// goes back to the pool after the call.

// structArgs holds the copies of the structs that one call passes by reference.
type structArgs struct {
	viewport  mtlViewport
	scissor   mtlScissorRect
	region    mtlRegion
	srcOrigin mtlOrigin
	dstOrigin mtlOrigin
	size      mtlSize
}

var structArgsPool = sync.Pool{New: func() any { return new(structArgs) }}

// sendClearColor passes the four doubles of an MTLClearColor in d0 to d3.
var sendClearColor func(id objc.ID, sel objc.SEL, red, green, blue, alpha float64)

// registerStructSenders builds the senders of this file. loadRuntime calls it.
func registerStructSenders() {
	purego.RegisterFunc(&sendClearColor, objcMsgSend)
}

// setClearColor sets the clear color of a color attachment of a render pass descriptor.
func setClearColor(attachment objc.ID, c mtlClearColor) {
	sendClearColor(attachment, selSetClearColor, c.red, c.green, c.blue, c.alpha)
}

// setClearDepth sets the clear depth of the depth attachment of a render pass descriptor: a double in d0.
func setClearDepth(attachment objc.ID, depth float64) {
	sendFloat64(attachment, selSetClearDepth, depth)
}

// setViewport sets the viewport of the next draws. Metal takes a negative origin and a size past the
// target as they are.
func (e mtlRenderCommandEncoder) setViewport(v mtlViewport) {
	a := structArgsPool.Get().(*structArgs)
	a.viewport = v
	msgSend(e.id, selSetViewport, uintptr(unsafe.Pointer(&a.viewport)))
	structArgsPool.Put(a)
}

// setScissorRect sets the scissor of the next draws. The rectangle is inside the target and not empty.
func (e mtlRenderCommandEncoder) setScissorRect(r mtlScissorRect) {
	a := structArgsPool.Get().(*structArgs)
	a.scissor = r
	msgSend(e.id, selSetScissorRect, uintptr(unsafe.Pointer(&a.scissor)))
	structArgsPool.Put(a)
}

// setVertexBufferWithStride binds a buffer to an index of the buffer table of the vertex function with
// the stride of its elements. The layout of the index has mtlBufferLayoutStrideDynamic. Four integers:
// x2 to x5.
func (e mtlRenderCommandEncoder) setVertexBufferWithStride(b mtlBuffer, offset, stride, index int) {
	msgSend(e.id, selSetVertexBufferStride, uintptr(b.id), uintptr(offset), uintptr(stride), uintptr(index))
}

// drawPrimitives draws instanceCount instances of vertexCount vertices from vertexStart. instanceCount is
// at least 1. Five integers: x2 to x6.
func (e mtlRenderCommandEncoder) drawPrimitives(typ mtlPrimitiveType, vertexStart, vertexCount, instanceCount, baseInstance int) {
	msgSend(e.id, selDrawPrimitives,
		uintptr(typ), uintptr(vertexStart), uintptr(vertexCount), uintptr(instanceCount), uintptr(baseInstance))
}

// drawIndexedPrimitives draws instanceCount instances of indexCount indexes, which start at
// indexBufferOffset bytes of the index buffer. It adds baseVertex, which can be negative, to each index.
// instanceCount is at least 1. Eight integers: x2 to x7, then baseVertex and baseInstance on the stack.
func (e mtlRenderCommandEncoder) drawIndexedPrimitives(typ mtlPrimitiveType, indexCount int, indexType mtlIndexType, indexBuffer mtlBuffer, indexBufferOffset, instanceCount, baseVertex, baseInstance int) {
	msgSend(e.id, selDrawIndexedPrimitives,
		uintptr(typ), uintptr(indexCount), uintptr(indexType), uintptr(indexBuffer.id), uintptr(indexBufferOffset),
		uintptr(instanceCount), uintptr(baseVertex), uintptr(baseInstance))
}

// copyFromBufferToTexture copies rows of bytesPerRow bytes from a buffer to a rectangle of level 0 of a
// texture. x2 to x7 hold the buffer, the offset, the two byte counts, the address of the size, and the
// texture. The slice, the level, and the address of the origin go on the stack.
func (e mtlBlitCommandEncoder) copyFromBufferToTexture(src mtlBuffer, srcOffset, bytesPerRow, bytesPerImage int, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin) {
	a := structArgsPool.Get().(*structArgs)
	a.size, a.dstOrigin = size, dstOrigin
	msgSend(e.id, selCopyFromBufferToTexture,
		uintptr(src.id), uintptr(srcOffset), uintptr(bytesPerRow), uintptr(bytesPerImage), uintptr(unsafe.Pointer(&a.size)),
		uintptr(dst.id), 0, 0, uintptr(unsafe.Pointer(&a.dstOrigin)))
	structArgsPool.Put(a)
}

// copyFromBufferToTextureWithOptions is copyFromBufferToTexture with blit options, which name the depth
// or the stencil of a texture that has both. The options are one more stack word.
func (e mtlBlitCommandEncoder) copyFromBufferToTextureWithOptions(src mtlBuffer, srcOffset, bytesPerRow, bytesPerImage int, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin, options mtlBlitOption) {
	a := structArgsPool.Get().(*structArgs)
	a.size, a.dstOrigin = size, dstOrigin
	msgSend(e.id, selCopyFromBufferToTextureOption,
		uintptr(src.id), uintptr(srcOffset), uintptr(bytesPerRow), uintptr(bytesPerImage), uintptr(unsafe.Pointer(&a.size)),
		uintptr(dst.id), 0, 0, uintptr(unsafe.Pointer(&a.dstOrigin)), uintptr(options))
	structArgsPool.Put(a)
}

// copyFromTextureToBuffer copies a rectangle of level 0 of a texture to rows of bytesPerRow bytes of a
// buffer. x2 to x7 hold the texture, the slice, the level, the addresses of the origin and of the size,
// and the buffer. The offset and the two byte counts go on the stack.
func (e mtlBlitCommandEncoder) copyFromTextureToBuffer(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlBuffer, dstOffset, bytesPerRow, bytesPerImage int) {
	a := structArgsPool.Get().(*structArgs)
	a.srcOrigin, a.size = srcOrigin, size
	msgSend(e.id, selCopyFromTextureToBuffer,
		uintptr(src.id), 0, 0, uintptr(unsafe.Pointer(&a.srcOrigin)), uintptr(unsafe.Pointer(&a.size)),
		uintptr(dst.id), uintptr(dstOffset), uintptr(bytesPerRow), uintptr(bytesPerImage))
	structArgsPool.Put(a)
}

// copyFromTextureToBufferWithOptions is copyFromTextureToBuffer with blit options, which name the depth
// or the stencil of a texture that has both. The options are one more stack word.
func (e mtlBlitCommandEncoder) copyFromTextureToBufferWithOptions(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlBuffer, dstOffset, bytesPerRow, bytesPerImage int, options mtlBlitOption) {
	a := structArgsPool.Get().(*structArgs)
	a.srcOrigin, a.size = srcOrigin, size
	msgSend(e.id, selCopyFromTextureToBufferOption,
		uintptr(src.id), 0, 0, uintptr(unsafe.Pointer(&a.srcOrigin)), uintptr(unsafe.Pointer(&a.size)),
		uintptr(dst.id), uintptr(dstOffset), uintptr(bytesPerRow), uintptr(bytesPerImage), uintptr(options))
	structArgsPool.Put(a)
}

// copyFromTextureToTexture copies a rectangle of level 0 of a texture to level 0 of another texture of
// the same format. x2 to x7 hold the source, its slice and level, the addresses of its origin and of the
// size, and the destination. Its slice, its level, and the address of its origin go on the stack.
func (e mtlBlitCommandEncoder) copyFromTextureToTexture(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin) {
	a := structArgsPool.Get().(*structArgs)
	a.srcOrigin, a.size, a.dstOrigin = srcOrigin, size, dstOrigin
	msgSend(e.id, selCopyFromTextureToTexture,
		uintptr(src.id), 0, 0, uintptr(unsafe.Pointer(&a.srcOrigin)), uintptr(unsafe.Pointer(&a.size)),
		uintptr(dst.id), 0, 0, uintptr(unsafe.Pointer(&a.dstOrigin)))
	structArgsPool.Put(a)
}

// fillBuffer sets the bytes of the range of a buffer to value. The NSRange takes x3 and x4, between the
// buffer in x2 and the value in x5.
func (e mtlBlitCommandEncoder) fillBuffer(b mtlBuffer, r nsRange, value uint8) {
	msgSend(e.id, selFillBuffer, uintptr(b.id), r.location, r.length, uintptr(value))
}

// newTextureView sends newTextureViewWithPixelFormat:textureType:levels:slices:swizzle:. The two NSRange
// take x4 to x7, and the swizzle is the low four bytes of the first stack word.
func (t mtlTexture) newTextureView(format mtlPixelFormat, typ mtlTextureType, levels, slices nsRange, swizzle mtlTextureSwizzleChannels) objc.ID {
	return objc.ID(msgSend(t.id, selNewTextureView,
		uintptr(format), uintptr(typ), levels.location, levels.length, slices.location, slices.length, swizzle.packed()))
}

// replaceRegionBytes sends replaceRegion:mipmapLevel:withBytes:bytesPerRow:. The region goes by
// reference in x2.
func (t mtlTexture) replaceRegionBytes(region mtlRegion, level uintptr, bytes unsafe.Pointer, bytesPerRow uintptr) {
	a := structArgsPool.Get().(*structArgs)
	a.region = region
	msgSend(t.id, selReplaceRegion, uintptr(unsafe.Pointer(&a.region)), level, uintptr(bytes), bytesPerRow)
	structArgsPool.Put(a)
}

// getBytesRegion sends getBytes:bytesPerRow:fromRegion:mipmapLevel:. The region goes by reference in x4.
func (t mtlTexture) getBytesRegion(bytes unsafe.Pointer, bytesPerRow uintptr, region mtlRegion, level uintptr) {
	a := structArgsPool.Get().(*structArgs)
	a.region = region
	msgSend(t.id, selGetBytes, uintptr(bytes), bytesPerRow, uintptr(unsafe.Pointer(&a.region)), level)
	structArgsPool.Put(a)
}
