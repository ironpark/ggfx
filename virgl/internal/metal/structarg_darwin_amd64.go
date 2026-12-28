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
	"math"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// The calls of this file pass a struct, a double, or more arguments than the registers hold. On amd64
// (System V) objc_msgSend takes the receiver in rdi, the selector in rsi, and the arguments as follows.
//
//   - An integer or a pointer goes in the next of rdx, rcx, r8, and r9, and after them on the stack, one
//     word each.
//   - A struct of more than 16 bytes has the class MEMORY: its bytes go on the stack, and it takes no
//     register. MTLViewport, MTLScissorRect, MTLClearColor, MTLOrigin, MTLSize, and MTLRegion are such
//     structs. Their fields are doubles or 64-bit integers, so each field is one stack word.
//   - A struct of at most 16 bytes of integers goes in as many integer registers when that many are
//     free, and whole on the stack when they are not. NSRange takes two, MTLTextureSwizzleChannels one.
//   - The stack holds the arguments that are there in the order of the arguments, whichever kind they are.
//   - A double goes in xmm0.
//
// So the words of a call are the integer arguments that get a register, then the stack words in argument
// order. msgSend puts its first four words after the selector in rdx, rcx, r8, and r9, and the rest on the
// stack. A call with fewer than four integer arguments before its stack words passes 0 for the registers
// that it does not use: the callee does not read them.
//
// No call here uses objc_msgSend_stret. That function is for a method that returns a struct in memory,
// and none of these methods returns a struct. A struct argument takes the plain objc_msgSend.
//
// Each layout is the one that clang emits for the same Objective-C call for x86_64: the words of every
// call of this file were compared with that assembly. The calls did not run on an Intel Mac. The tests of
// the package check them on the GPU wherever the package runs.

// registerStructSenders builds the senders of this file. loadRuntime calls it. amd64 needs none: a
// struct of doubles goes on the stack as words, which msgSend passes.
func registerStructSenders() {}

// f64 returns the bits of a double, the word that it is on the stack.
func f64(v float64) uintptr {
	return uintptr(math.Float64bits(v))
}

// setClearColor sets the clear color of a color attachment of a render pass descriptor. No argument takes
// a register, and the four doubles are four stack words.
func setClearColor(attachment objc.ID, c mtlClearColor) {
	msgSend(attachment, selSetClearColor, 0, 0, 0, 0,
		f64(c.red), f64(c.green), f64(c.blue), f64(c.alpha))
}

// setClearDepth sets the clear depth of the depth attachment of a render pass descriptor: a double in
// xmm0.
func setClearDepth(attachment objc.ID, depth float64) {
	sendFloat64(attachment, selSetClearDepth, depth)
}

// setViewport sets the viewport of the next draws. Metal takes a negative origin and a size past the
// target as they are. No argument takes a register, and the six doubles are six stack words.
func (e mtlRenderCommandEncoder) setViewport(v mtlViewport) {
	msgSend(e.id, selSetViewport, 0, 0, 0, 0,
		f64(v.originX), f64(v.originY), f64(v.width), f64(v.height), f64(v.znear), f64(v.zfar))
}

// setScissorRect sets the scissor of the next draws. The rectangle is inside the target and not empty.
// No argument takes a register, and the four integers are four stack words.
func (e mtlRenderCommandEncoder) setScissorRect(r mtlScissorRect) {
	msgSend(e.id, selSetScissorRect, 0, 0, 0, 0, r.x, r.y, r.width, r.height)
}

// setVertexBufferWithStride binds a buffer to an index of the buffer table of the vertex function with
// the stride of its elements. The layout of the index has mtlBufferLayoutStrideDynamic. Four integers:
// rdx, rcx, r8, and r9.
func (e mtlRenderCommandEncoder) setVertexBufferWithStride(b mtlBuffer, offset, stride, index int) {
	msgSend(e.id, selSetVertexBufferStride, uintptr(b.id), uintptr(offset), uintptr(stride), uintptr(index))
}

// drawPrimitives draws instanceCount instances of vertexCount vertices from vertexStart. instanceCount is
// at least 1. Five integers: four registers, then baseInstance on the stack.
func (e mtlRenderCommandEncoder) drawPrimitives(typ mtlPrimitiveType, vertexStart, vertexCount, instanceCount, baseInstance int) {
	msgSend(e.id, selDrawPrimitives,
		uintptr(typ), uintptr(vertexStart), uintptr(vertexCount), uintptr(instanceCount), uintptr(baseInstance))
}

// drawIndexedPrimitives draws instanceCount instances of indexCount indexes, which start at
// indexBufferOffset bytes of the index buffer. It adds baseVertex, which can be negative, to each index.
// instanceCount is at least 1. Eight integers: four registers, then four stack words.
func (e mtlRenderCommandEncoder) drawIndexedPrimitives(typ mtlPrimitiveType, indexCount int, indexType mtlIndexType, indexBuffer mtlBuffer, indexBufferOffset, instanceCount, baseVertex, baseInstance int) {
	msgSend(e.id, selDrawIndexedPrimitives,
		uintptr(typ), uintptr(indexCount), uintptr(indexType), uintptr(indexBuffer.id), uintptr(indexBufferOffset),
		uintptr(instanceCount), uintptr(baseVertex), uintptr(baseInstance))
}

// copyFromBufferToTexture copies rows of bytesPerRow bytes from a buffer to a rectangle of level 0 of a
// texture. The buffer, the offset, and the two byte counts take the registers. The stack holds the size,
// the texture, the slice, the level, and the origin.
func (e mtlBlitCommandEncoder) copyFromBufferToTexture(src mtlBuffer, srcOffset, bytesPerRow, bytesPerImage int, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin) {
	msgSend(e.id, selCopyFromBufferToTexture,
		uintptr(src.id), uintptr(srcOffset), uintptr(bytesPerRow), uintptr(bytesPerImage),
		size.width, size.height, size.depth,
		uintptr(dst.id), 0, 0,
		dstOrigin.x, dstOrigin.y, dstOrigin.z)
}

// copyFromBufferToTextureWithOptions is copyFromBufferToTexture with blit options, which name the depth
// or the stencil of a texture that has both. The options are one more stack word.
func (e mtlBlitCommandEncoder) copyFromBufferToTextureWithOptions(src mtlBuffer, srcOffset, bytesPerRow, bytesPerImage int, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin, options mtlBlitOption) {
	msgSend(e.id, selCopyFromBufferToTextureOption,
		uintptr(src.id), uintptr(srcOffset), uintptr(bytesPerRow), uintptr(bytesPerImage),
		size.width, size.height, size.depth,
		uintptr(dst.id), 0, 0,
		dstOrigin.x, dstOrigin.y, dstOrigin.z,
		uintptr(options))
}

// copyFromTextureToBuffer copies a rectangle of level 0 of a texture to rows of bytesPerRow bytes of a
// buffer. The texture, the slice, the level, and the buffer take the registers: the origin and the size
// between them take none. The stack holds the origin, the size, the offset, and the two byte counts.
func (e mtlBlitCommandEncoder) copyFromTextureToBuffer(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlBuffer, dstOffset, bytesPerRow, bytesPerImage int) {
	msgSend(e.id, selCopyFromTextureToBuffer,
		uintptr(src.id), 0, 0, uintptr(dst.id),
		srcOrigin.x, srcOrigin.y, srcOrigin.z,
		size.width, size.height, size.depth,
		uintptr(dstOffset), uintptr(bytesPerRow), uintptr(bytesPerImage))
}

// copyFromTextureToBufferWithOptions is copyFromTextureToBuffer with blit options, which name the depth
// or the stencil of a texture that has both. The options are one more stack word.
func (e mtlBlitCommandEncoder) copyFromTextureToBufferWithOptions(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlBuffer, dstOffset, bytesPerRow, bytesPerImage int, options mtlBlitOption) {
	msgSend(e.id, selCopyFromTextureToBufferOption,
		uintptr(src.id), 0, 0, uintptr(dst.id),
		srcOrigin.x, srcOrigin.y, srcOrigin.z,
		size.width, size.height, size.depth,
		uintptr(dstOffset), uintptr(bytesPerRow), uintptr(bytesPerImage),
		uintptr(options))
}

// copyFromTextureToTexture copies a rectangle of level 0 of a texture to level 0 of another texture of
// the same format. The source, its slice and level, and the destination take the registers. The stack
// holds the source origin, the size, the slice and the level of the destination, and its origin: 17 words
// with the receiver and the selector.
func (e mtlBlitCommandEncoder) copyFromTextureToTexture(src mtlTexture, srcOrigin mtlOrigin, size mtlSize, dst mtlTexture, dstOrigin mtlOrigin) {
	msgSend(e.id, selCopyFromTextureToTexture,
		uintptr(src.id), 0, 0, uintptr(dst.id),
		srcOrigin.x, srcOrigin.y, srcOrigin.z,
		size.width, size.height, size.depth,
		0, 0,
		dstOrigin.x, dstOrigin.y, dstOrigin.z)
}

// fillBuffer sets the bytes of the range of a buffer to value. The buffer takes rdx, the NSRange rcx and
// r8, and the value r9.
func (e mtlBlitCommandEncoder) fillBuffer(b mtlBuffer, r nsRange, value uint8) {
	msgSend(e.id, selFillBuffer, uintptr(b.id), r.location, r.length, uintptr(value))
}

// newTextureView sends newTextureViewWithPixelFormat:textureType:levels:slices:swizzle:. The format and
// the type take rdx and rcx, and the levels r8 and r9. No register is free for the slices, so they go
// whole on the stack, and the swizzle follows them in the low four bytes of a stack word.
func (t mtlTexture) newTextureView(format mtlPixelFormat, typ mtlTextureType, levels, slices nsRange, swizzle mtlTextureSwizzleChannels) objc.ID {
	return objc.ID(msgSend(t.id, selNewTextureView,
		uintptr(format), uintptr(typ), levels.location, levels.length, slices.location, slices.length, swizzle.packed()))
}

// replaceRegionBytes sends replaceRegion:mipmapLevel:withBytes:bytesPerRow:. The level, the bytes, and
// the row length take rdx, rcx, and r8. The region is six stack words.
func (t mtlTexture) replaceRegionBytes(region mtlRegion, level uintptr, bytes unsafe.Pointer, bytesPerRow uintptr) {
	msgSend(t.id, selReplaceRegion, level, uintptr(bytes), bytesPerRow, 0,
		region.origin.x, region.origin.y, region.origin.z, region.size.width, region.size.height, region.size.depth)
}

// getBytesRegion sends getBytes:bytesPerRow:fromRegion:mipmapLevel:. The bytes, the row length, and the
// level take rdx, rcx, and r8. The region is six stack words.
func (t mtlTexture) getBytesRegion(bytes unsafe.Pointer, bytesPerRow uintptr, region mtlRegion, level uintptr) {
	msgSend(t.id, selGetBytes, uintptr(bytes), bytesPerRow, level, 0,
		region.origin.x, region.origin.y, region.origin.z, region.size.width, region.size.height, region.size.depth)
}
