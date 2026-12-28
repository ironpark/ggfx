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
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The tests of this file run on the Metal device of the machine. They check what the GPU did with each
// value, so a wrong argument layout fails a test and does not pass by chance. Every test also passes with
// MTL_DEBUG_LAYER=1, the validation layer of Metal, which stops the process at a wrong call.

// fixture is the device and the queue of one test.
type fixture struct {
	t     *testing.T
	dev   mtlDevice
	queue mtlCommandQueue
}

// newFixture opens the device. A Mac that runs these tests has a Metal device, so no device is a failure
// and not a skip.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	dev, err := createSystemDefaultDevice()
	if err != nil {
		t.Fatalf("createSystemDefaultDevice: %v", err)
	}
	queue := dev.newCommandQueue()
	if queue.id == 0 {
		dev.release()
		t.Fatal("newCommandQueue returned nil")
	}
	t.Cleanup(func() {
		queue.release()
		dev.release()
	})
	return &fixture{t: t, dev: dev, queue: queue}
}

// run encodes one command buffer, commits it, and waits until the GPU ran it.
func (f *fixture) run(encode func(cb mtlCommandBuffer)) {
	f.t.Helper()
	withAutoreleasePool(func() {
		cb := f.queue.commandBuffer()
		if cb.id == 0 {
			f.t.Fatal("commandBuffer returned nil")
		}
		defer cb.release()
		encode(cb)
		cb.commit()
		cb.waitUntilCompleted()
		if s := cb.status(); s != mtlCommandBufferStatusCompleted {
			f.t.Fatalf("the command buffer has status %d: %v", s, cb.err())
		}
		if e := cb.err(); e != nil {
			f.t.Fatalf("a completed command buffer has the error %v", e)
		}
	})
}

// render runs one render pass.
func (f *fixture) render(desc *mtlRenderPassDescriptor, encode func(enc mtlRenderCommandEncoder)) {
	f.t.Helper()
	f.run(func(cb mtlCommandBuffer) {
		enc := cb.renderCommandEncoder(desc)
		if enc.id == 0 {
			f.t.Fatal("renderCommandEncoder returned nil")
		}
		if encode != nil {
			encode(enc)
		}
		enc.endEncoding()
		enc.release()
	})
}

// blit runs one blit encoder.
func (f *fixture) blit(encode func(enc mtlBlitCommandEncoder)) {
	f.t.Helper()
	f.run(func(cb mtlCommandBuffer) {
		enc := cb.blitCommandEncoder()
		if enc.id == 0 {
			f.t.Fatal("blitCommandEncoder returned nil")
		}
		encode(enc)
		enc.endEncoding()
		enc.release()
	})
}

func (f *fixture) texture(w, h int, format mtlPixelFormat, mode mtlStorageMode, usage mtlTextureUsage) mtlTexture {
	f.t.Helper()
	tex := f.dev.newTexture(w, h, format, mode, usage)
	if tex.id == 0 {
		f.t.Fatalf("newTexture(%d, %d, %d) returned nil", w, h, format)
	}
	f.t.Cleanup(tex.release)
	return tex
}

// buffer returns a shared buffer with the bytes p.
func (f *fixture) buffer(p []byte) mtlBuffer {
	f.t.Helper()
	buf := f.dev.newBufferWithLength(uintptr(len(p)), mtlResourceStorageModeShared)
	if buf.id == 0 {
		f.t.Fatalf("newBufferWithLength(%d) returned nil", len(p))
	}
	f.t.Cleanup(buf.release)
	copy(buf.bytes(), p)
	return buf
}

func (f *fixture) library(src string, safeMath bool) mtlLibrary {
	f.t.Helper()
	lib, merr := f.dev.newLibraryWithSource(src, safeMath, true)
	if merr != nil {
		f.t.Fatalf("newLibraryWithSource: %v", merr)
	}
	f.t.Cleanup(lib.release)
	return lib
}

func (f *fixture) function(lib mtlLibrary, name string) mtlFunction {
	f.t.Helper()
	fn := lib.newFunctionWithName(name)
	if fn.id == 0 {
		f.t.Fatalf("the library has no function %q", name)
	}
	f.t.Cleanup(fn.release)
	return fn
}

func (f *fixture) pipeline(desc *mtlRenderPipelineDescriptor) mtlRenderPipelineState {
	f.t.Helper()
	state, merr := f.dev.newRenderPipelineState(desc)
	if merr != nil {
		f.t.Fatalf("newRenderPipelineState: %v", merr)
	}
	f.t.Cleanup(state.release)
	return state
}

func (f *fixture) depthStencil(desc *mtlDepthStencilDescriptor) mtlDepthStencilState {
	f.t.Helper()
	state := f.dev.newDepthStencilState(desc)
	if state.id == 0 {
		f.t.Fatal("newDepthStencilState returned nil")
	}
	f.t.Cleanup(state.release)
	return state
}

func (f *fixture) sampler(desc *mtlSamplerDescriptor) mtlSamplerState {
	f.t.Helper()
	state := f.dev.newSamplerState(desc)
	if state.id == 0 {
		f.t.Fatal("newSamplerState returned nil")
	}
	f.t.Cleanup(state.release)
	return state
}

// read returns the w by h texels at (x, y) of a texture, in rows of w texels of size bytes each. The
// option names the depth or the stencil of a texture that has both.
func (f *fixture) read(tex mtlTexture, x, y, w, h, size int, option mtlBlitOption) []byte {
	f.t.Helper()
	buf := f.buffer(make([]byte, w*h*size))
	f.blit(func(enc mtlBlitCommandEncoder) {
		origin := mtlOrigin{x: uintptr(x), y: uintptr(y)}
		extent := mtlSize{width: uintptr(w), height: uintptr(h), depth: 1}
		if option == mtlBlitOptionNone {
			enc.copyFromTextureToBuffer(tex, origin, extent, buf, 0, w*size, w*h*size)
		} else {
			enc.copyFromTextureToBufferWithOptions(tex, origin, extent, buf, 0, w*size, w*h*size, option)
		}
	})
	return bytes.Clone(buf.bytes())
}

// opaque returns a color attachment of a pipeline that writes every channel and does not blend.
func opaque(format mtlPixelFormat) mtlRenderPipelineColorAttachment {
	return mtlRenderPipelineColorAttachment{
		pixelFormat:                 format,
		sourceRGBBlendFactor:        mtlBlendFactorOne,
		destinationRGBBlendFactor:   mtlBlendFactorZero,
		sourceAlphaBlendFactor:      mtlBlendFactorOne,
		destinationAlphaBlendFactor: mtlBlendFactorZero,
		writeMask:                   mtlColorWriteMaskAll,
	}
}

// quadMSL draws two triangles that cover clip space exactly, so the texels that a draw paints are the
// viewport and the scissor. The vertex function writes [[point_size]] and still draws triangles: the
// pipeline states leave the input topology unspecified.
const quadMSL = `
#include <metal_stdlib>
using namespace metal;

struct QuadParams {
    float4 color; // color of color_fs, coordinate of sample_fs
    float4 misc;  // x is the clip depth
};

struct QuadOut {
    float4 position [[position]];
    float2 uv [[user(uv)]];
    float size [[point_size]];
};

// QuadIn is QuadOut as a fragment function reads it: without the point size.
struct QuadIn {
    float4 position [[position]];
    float2 uv [[user(uv)]];
};

vertex QuadOut quad_vs(uint vid [[vertex_id]], constant QuadParams& p [[buffer(0)]]) {
    const float2 corners[6] = {
        float2(-1.0, -1.0), float2(1.0, -1.0), float2(-1.0, 1.0),
        float2(-1.0, 1.0), float2(1.0, -1.0), float2(1.0, 1.0),
    };
    QuadOut o;
    o.position = float4(corners[vid], p.misc.x, 1.0);
    o.uv = corners[vid] * float2(0.5, -0.5) + 0.5;
    o.size = 1.0;
    return o;
}

fragment float4 color_fs(QuadIn in [[stage_in]], constant QuadParams& p [[buffer(0)]]) {
    return p.color;
}

// sample_fs reads a texture at the texel under the fragment.
fragment float4 sample_fs(QuadIn in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.uv);
}

// sample_at_fs reads a texture at one coordinate.
fragment float4 sample_at_fs(QuadIn in [[stage_in]], constant QuadParams& p [[buffer(0)]],
                             texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) {
    return t.sample(s, p.color.xy);
}
`

// quadParams returns the bytes of a QuadParams.
func quadParams(color [4]float32, depth float32) []byte {
	p := make([]byte, 32)
	for i, v := range color {
		binary.LittleEndian.PutUint32(p[4*i:], math.Float32bits(v))
	}
	binary.LittleEndian.PutUint32(p[16:], math.Float32bits(depth))
	return p
}

// drawQuad draws the quad with a QuadParams buffer for both functions.
func drawQuad(enc mtlRenderCommandEncoder, params mtlBuffer) {
	enc.setVertexBuffer(params, 0, 0)
	enc.setFragmentBuffer(params, 0, 0)
	enc.drawPrimitives(mtlPrimitiveTypeTriangle, 0, 6, 1, 0)
}

// quadPipeline returns a pipeline state of the quad for a color format, with or without a depth and
// stencil attachment.
func (f *fixture) quadPipeline(fragment string, color mtlRenderPipelineColorAttachment, depth bool) mtlRenderPipelineState {
	f.t.Helper()
	lib := f.library(quadMSL, true)
	desc := &mtlRenderPipelineDescriptor{
		vertexFunction:   f.function(lib, "quad_vs"),
		fragmentFunction: f.function(lib, fragment),
		colorAttachment:  color,
	}
	if depth {
		desc.depthAttachmentPixelFormat = mtlPixelFormatDepth32Float_Stencil8
		desc.stencilAttachmentPixelFormat = mtlPixelFormatDepth32Float_Stencil8
	}
	return f.pipeline(desc)
}

func floats(p []byte) []float32 {
	out := make([]float32, len(p)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(p[4*i:]))
	}
	return out
}

// half returns the value of a 16-bit float.
func half(h uint16) float64 {
	sign := 1.0
	if h>>15 != 0 {
		sign = -1
	}
	exp, man := int(h>>10)&0x1f, float64(h&0x3ff)
	switch exp {
	case 0:
		return sign * math.Ldexp(man/1024, -14)
	case 31:
		if man != 0 {
			return math.NaN()
		}
		return math.Inf(int(sign))
	}
	return sign * math.Ldexp(1+man/1024, exp-15)
}

func halves(p []byte) []float64 {
	out := make([]float64, len(p)/2)
	for i := range out {
		out[i] = half(binary.LittleEndian.Uint16(p[2*i:]))
	}
	return out
}

// className returns the name of the class of an object.
func className(t *testing.T, id objc.ID) string {
	t.Helper()
	fn, err := purego.Dlsym(purego.RTLD_DEFAULT, "object_getClassName")
	if err != nil {
		t.Fatal(err)
	}
	p, _, _ := purego.SyscallN(fn, uintptr(id))
	if p == 0 {
		return ""
	}
	var name []byte
	for q := ptrOf(p); *(*byte)(q) != 0; q = unsafe.Add(q, 1) {
		name = append(name, *(*byte)(q))
	}
	return string(name)
}

// TestDevice opens the device and checks what the package needs from it.
func TestDevice(t *testing.T) {
	f := newFixture(t)
	name := f.dev.name()
	if name == "" {
		t.Error("the device has no name")
	}
	if !f.dev.supportsDynamicStride() {
		t.Error("supportsDynamicStride() = false, want true on macOS 14 or later")
	}
	class := className(t, f.dev.id)
	t.Logf("device %q, class %s, unified memory %v", name, class, f.dev.hasUnifiedMemory())
	// The debug layer wraps the device. A run that asks for the layer must have it, or the run proves
	// nothing about validation.
	if os.Getenv("MTL_DEBUG_LAYER") == "1" && !strings.Contains(class, "Debug") {
		t.Errorf("MTL_DEBUG_LAYER=1 and the device class is %s, not a debug device", class)
	}

	buf := f.dev.newBufferWithLength(4096, mtlResourceStorageModeShared)
	if buf.id == 0 {
		t.Fatal("newBufferWithLength returned nil")
	}
	defer buf.release()
	if n := buf.length(); n != 4096 {
		t.Errorf("length() = %d, want 4096", n)
	}
	b := buf.bytes()
	if len(b) != 4096 || buf.contents() == nil {
		t.Fatalf("bytes() has %d bytes at %p", len(b), buf.contents())
	}
	for i, v := range b {
		if v != 0 {
			t.Fatalf("byte %d of a new buffer is %#x, want 0", i, v)
		}
	}
	private := f.dev.newBufferWithLength(4096, mtlResourceStorageModePrivate)
	if private.id == 0 {
		t.Fatal("newBufferWithLength of a private buffer returned nil")
	}
	defer private.release()
	if n := private.length(); n != 4096 {
		t.Errorf("length() of a private buffer = %d, want 4096", n)
	}

	tex := f.texture(7, 5, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageShaderRead)
	if tex.width() != 7 || tex.height() != 5 || tex.pixelFormat() != mtlPixelFormatRGBA8Unorm {
		t.Errorf("texture is %d by %d of format %d", tex.width(), tex.height(), tex.pixelFormat())
	}
}

// TestSelectors checks that every selector of the package names a method of the object that gets it. A
// message with a misspelled selector raises an exception, which ends the process.
func TestSelectors(t *testing.T) {
	f := newFixture(t)
	check := func(kind string, id objc.ID, sels ...objc.SEL) {
		t.Helper()
		if id == 0 {
			t.Errorf("%s is nil", kind)
			return
		}
		for i, sel := range sels {
			if !respondsToSelector(id, sel) {
				t.Errorf("%s (%s) has no method for selector %d of its list", kind, className(t, id), i)
			}
		}
	}
	newObject := func(class objc.Class) objc.ID {
		id := objc.ID(msgSend(objc.ID(class), selNew))
		t.Cleanup(func() { release(id) })
		return id
	}

	check("device", f.dev.id, selName, selIsLowPower, selIsRemovable, selHasUnifiedMemory, selCurrentAllocatedSize,
		selNewCommandQueue, selNewBufferWithLengthOptions, selNewTextureWithDescriptor,
		selNewLibraryWithSourceOptionsError, selNewRenderPipelineState, selNewDepthStencilState, selNewSamplerState)
	check("command queue", f.queue.id, selCommandBuffer)

	str := nsString("text")
	defer release(str)
	check("string", str, selDataUsingEncodingAllowLossyConversion, selLength, selRetain, selRelease, selRespondsToSelector)
	withAutoreleasePool(func() {
		check("data", objc.ID(msgSend(str, selDataUsingEncodingAllowLossyConversion, nsUTF8StringEncoding, 1)), selBytes, selLength)
	})
	check("string class", objc.ID(classNSString), selAlloc, selNew)
	check("allocated string", objc.ID(msgSend(objc.ID(classNSString), selAlloc)), selInitWithBytesLengthEncoding)

	_, merr := f.dev.newLibraryWithSource("no shader", true, true)
	if merr == nil {
		t.Fatal("a wrong shader compiled")
	}
	withAutoreleasePool(func() {
		var nsErr objc.ID
		source := nsString("no shader")
		defer release(source)
		msgSend(f.dev.id, selNewLibraryWithSourceOptionsError, uintptr(source), 0, uintptr(unsafe.Pointer(&nsErr)))
		check("error", nsErr, selDomain, selCode, selLocalizedDescription)
	})

	check("compile options", newObject(classMTLCompileOptions), selSetLanguageVersion, selSetFastMathEnabled,
		selSetMathMode, selSetMathFloatingPointFunctions, selSetPreserveInvariance)
	check("texture descriptor", newObject(classMTLTextureDescriptor), selSetTextureType, selSetPixelFormat, selSetWidth,
		selSetHeight, selSetStorageMode, selSetUsage)

	rpd := newObject(classMTLRenderPipelineDescriptor)
	check("render pipeline descriptor", rpd, selSetVertexFunction, selSetFragmentFunction, selSetVertexDescriptor,
		selColorAttachments, selSetDepthAttachmentPixelFormat, selSetStencilAttachmentPixelFormat)
	colors := objc.ID(msgSend(rpd, selColorAttachments))
	check("pipeline color attachments", colors, selObjectAtIndexedSubscript)
	check("pipeline color attachment", objc.ID(msgSend(colors, selObjectAtIndexedSubscript, 0)), selSetPixelFormat,
		selSetBlendingEnabled, selSetSourceRGBBlendFactor, selSetDestinationRGBBlendFactor, selSetRgbBlendOperation,
		selSetSourceAlphaBlendFactor, selSetDestinationAlphaBlendFactor, selSetAlphaBlendOperation, selSetWriteMask)
	vd := newObject(classMTLVertexDescriptor)
	check("vertex descriptor", vd, selAttributes, selLayouts)
	attributes, layouts := objc.ID(msgSend(vd, selAttributes)), objc.ID(msgSend(vd, selLayouts))
	check("vertex attributes", attributes, selObjectAtIndexedSubscript)
	check("vertex attribute", objc.ID(msgSend(attributes, selObjectAtIndexedSubscript, 0)), selSetFormat, selSetOffset, selSetBufferIndex)
	check("vertex layouts", layouts, selObjectAtIndexedSubscript)
	check("vertex layout", objc.ID(msgSend(layouts, selObjectAtIndexedSubscript, 0)), selSetStride, selSetStepFunction, selSetStepRate)

	check("depth stencil descriptor", newObject(classMTLDepthStencilDescriptor), selSetDepthCompareFunction,
		selSetDepthWriteEnabled, selSetFrontFaceStencil, selSetBackFaceStencil)
	check("stencil descriptor", newObject(classMTLStencilDescriptor), selSetStencilCompareFunction,
		selSetStencilFailureOperation, selSetDepthFailureOperation, selSetDepthStencilPassOperation, selSetReadMask, selSetWriteMask)
	check("sampler descriptor", newObject(classMTLSamplerDescriptor), selSetMinFilter, selSetMagFilter, selSetMipFilter,
		selSetSAddressMode, selSetTAddressMode, selSetRAddressMode, selSetBorderColor, selSetLodMinClamp, selSetLodMaxClamp,
		selSetMaxAnisotropy)

	pass := newObject(classMTLRenderPassDescriptor)
	check("render pass descriptor", pass, selColorAttachments, selDepthAttachment, selStencilAttachment)
	check("pass color attachment", objc.ID(msgSend(objc.ID(msgSend(pass, selColorAttachments)), selObjectAtIndexedSubscript, 0)),
		selSetTexture, selSetLoadAction, selSetStoreAction, selSetClearColor)
	check("pass depth attachment", objc.ID(msgSend(pass, selDepthAttachment)), selSetTexture, selSetLoadAction, selSetStoreAction, selSetClearDepth)
	check("pass stencil attachment", objc.ID(msgSend(pass, selStencilAttachment)), selSetTexture, selSetLoadAction, selSetStoreAction, selSetClearStencil)

	buf := f.buffer(make([]byte, 16))
	check("buffer", buf.id, selLength, selContents)
	tex := f.texture(2, 2, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	check("texture", tex.id, selWidth, selHeight, selPixelFormat, selNewTextureView, selReplaceRegion, selGetBytes)
	lib := f.library(quadMSL, true)
	check("library", lib.id, selNewFunctionWithName)

	f.run(func(cb mtlCommandBuffer) {
		check("command buffer", cb.id, selCommit, selWaitUntilComplete, selStatus, selError, selRenderCommandEncoder, selBlitCommandEncoder)
		render := cb.renderCommandEncoder(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: tex, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		})
		check("render command encoder", render.id, selEndEncoding, selSetRenderPipelineState, selSetDepthStencilState,
			selSetStencilReferenceValue, selSetStencilReferenceValues, selSetViewport, selSetScissorRect, selSetCullMode,
			selSetFrontFacingWinding, selSetBlendColor, selSetVertexBuffer, selSetVertexBufferStride, selSetVertexBufferOffset,
			selSetVertexBufferOffsetStride, selSetVertexTexture, selSetVertexSamplerState, selSetFragmentBuffer,
			selSetFragmentBufferOffset, selSetFragmentTexture, selSetFragmentSamplerState, selDrawPrimitives, selDrawIndexedPrimitives)
		render.endEncoding()
		render.release()
		blit := cb.blitCommandEncoder()
		check("blit command encoder", blit.id, selEndEncoding, selCopyFromBufferToTexture, selCopyFromBufferToTextureOption,
			selCopyFromTextureToBuffer, selCopyFromTextureToBufferOption, selCopyFromTextureToTexture, selCopyFromBufferToBuffer,
			selFillBuffer, selSynchronizeResource)
		blit.endEncoding()
		blit.release()
	})
}

// vertexTextureMSL reads a texture in the vertex function, and takes its color from a buffer whose offset
// the test moves.
const vertexTextureMSL = `
#include <metal_stdlib>
using namespace metal;

struct Tint {
    float4 color;
};

struct TintOut {
    float4 position [[position]];
    float4 color [[user(color)]];
};

vertex TintOut tint_vs(uint vid [[vertex_id]], constant Tint& tint [[buffer(0)]],
                       texture2d<float> t [[texture(1)]], sampler s [[sampler(1)]]) {
    const float2 corners[6] = {
        float2(-1.0, -1.0), float2(1.0, -1.0), float2(-1.0, 1.0),
        float2(-1.0, 1.0), float2(1.0, -1.0), float2(1.0, 1.0),
    };
    TintOut o;
    o.position = float4(corners[vid], 0.0, 1.0);
    o.color = t.sample(s, float2(0.5), level(0.0)) * tint.color;
    return o;
}

fragment float4 tint_fs(TintOut in [[stage_in]], constant Tint& tint [[buffer(2)]]) {
    return in.color + tint.color;
}
`

// TestBufferOffsetsAndVertexTexture checks the offsets of the buffers of both functions, and the texture
// and the sampler of the vertex function.
func TestBufferOffsetsAndVertexTexture(t *testing.T) {
	f := newFixture(t)
	lib := f.library(vertexTextureMSL, true)
	pso := f.pipeline(&mtlRenderPipelineDescriptor{
		vertexFunction:   f.function(lib, "tint_vs"),
		fragmentFunction: f.function(lib, "tint_fs"),
		colorAttachment:  opaque(mtlPixelFormatRGBA8Unorm),
	})
	tex := f.texture(1, 1, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageShaderRead)
	src := f.buffer([]byte{255, 255, 255, 255})
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromBufferToTexture(src, 0, 4, 4, mtlSize{width: 1, height: 1, depth: 1}, tex, mtlOrigin{})
	})
	nearest := f.sampler(&mtlSamplerDescriptor{})
	// Three colors of 16 bytes each: the vertex function multiplies the white texel with one, and the
	// fragment function adds another.
	tints := make([]byte, 48)
	for i, v := range []float32{1, 1, 1, 1, 0.2, 0, 0, 0.4, 0, 0.6, 0, 0.2} {
		binary.LittleEndian.PutUint32(tints[4*i:], math.Float32bits(v))
	}
	buf := f.buffer(tints)
	target := f.texture(2, 2, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	f.render(&mtlRenderPassDescriptor{
		color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
	}, func(enc mtlRenderCommandEncoder) {
		enc.setRenderPipelineState(pso)
		enc.setVertexTexture(tex, 1)
		enc.setVertexSamplerState(nearest, 1)
		enc.setVertexBuffer(buf, 0, 0)
		enc.setFragmentBuffer(buf, 0, 2)
		enc.setVertexBufferOffset(16, 0)
		enc.setFragmentBufferOffset(32, 2)
		enc.drawPrimitives(mtlPrimitiveTypeTriangle, 0, 6, 1, 0)
	})
	// (0.2, 0, 0, 0.4) of the vertex function plus (0, 0.6, 0, 0.2) of the fragment function.
	if got, want := f.read(target, 0, 0, 2, 2, 4, mtlBlitOptionNone), bytes.Repeat([]byte{51, 153, 0, 153}, 4); !bytes.Equal(got, want) {
		t.Errorf("got % d, want % d", got, want)
	}
}

// TestStructLayout checks the sizes of the structs that go to Metal by value.
func TestStructLayout(t *testing.T) {
	sizes := []struct {
		name      string
		got, want uintptr
	}{
		{"mtlViewport", unsafe.Sizeof(mtlViewport{}), 48},
		{"mtlScissorRect", unsafe.Sizeof(mtlScissorRect{}), 32},
		{"mtlClearColor", unsafe.Sizeof(mtlClearColor{}), 32},
		{"mtlOrigin", unsafe.Sizeof(mtlOrigin{}), 24},
		{"mtlSize", unsafe.Sizeof(mtlSize{}), 24},
		{"mtlRegion", unsafe.Sizeof(mtlRegion{}), 48},
		{"nsRange", unsafe.Sizeof(nsRange{}), 16},
		{"mtlTextureSwizzleChannels", unsafe.Sizeof(mtlTextureSwizzleChannels{}), 4},
	}
	for _, s := range sizes {
		if s.got != s.want {
			t.Errorf("%s has %d bytes, want %d", s.name, s.got, s.want)
		}
	}
	c := mtlTextureSwizzleChannels{red: mtlTextureSwizzleRed, green: mtlTextureSwizzleZero, blue: mtlTextureSwizzleOne, alpha: mtlTextureSwizzleAlpha}
	if got, want := c.packed(), uintptr(0x05010002); got != want {
		t.Errorf("packed() = %#x, want %#x", got, want)
	}
	if mtlBufferLayoutStrideDynamic != math.MaxUint {
		t.Errorf("mtlBufferLayoutStrideDynamic = %#x, want NSUIntegerMax", uintptr(mtlBufferLayoutStrideDynamic))
	}
}

// sdkConstants pairs every constant of the package with its name in the Metal headers.
var sdkConstants = []struct {
	name  string
	value uintptr
}{
	{"MTLPixelFormatInvalid", uintptr(mtlPixelFormatInvalid)},
	{"MTLPixelFormatR8Unorm", uintptr(mtlPixelFormatR8Unorm)},
	{"MTLPixelFormatRGBA8Unorm", uintptr(mtlPixelFormatRGBA8Unorm)},
	{"MTLPixelFormatBGRA8Unorm", uintptr(mtlPixelFormatBGRA8Unorm)},
	{"MTLPixelFormatRGBA16Float", uintptr(mtlPixelFormatRGBA16Float)},
	{"MTLPixelFormatDepth32Float_Stencil8", uintptr(mtlPixelFormatDepth32Float_Stencil8)},
	{"MTLTextureType2D", uintptr(mtlTextureType2D)},
	{"MTLTextureSwizzleZero", uintptr(mtlTextureSwizzleZero)},
	{"MTLTextureSwizzleOne", uintptr(mtlTextureSwizzleOne)},
	{"MTLTextureSwizzleRed", uintptr(mtlTextureSwizzleRed)},
	{"MTLTextureSwizzleGreen", uintptr(mtlTextureSwizzleGreen)},
	{"MTLTextureSwizzleBlue", uintptr(mtlTextureSwizzleBlue)},
	{"MTLTextureSwizzleAlpha", uintptr(mtlTextureSwizzleAlpha)},
	{"MTLVertexFormatInvalid", uintptr(mtlVertexFormatInvalid)},
	{"MTLVertexFormatUChar4Normalized", uintptr(mtlVertexFormatUChar4Normalized)},
	{"MTLVertexFormatUShort2", uintptr(mtlVertexFormatUShort2)},
	{"MTLVertexFormatFloat", uintptr(mtlVertexFormatFloat)},
	{"MTLVertexFormatFloat2", uintptr(mtlVertexFormatFloat2)},
	{"MTLVertexFormatFloat3", uintptr(mtlVertexFormatFloat3)},
	{"MTLVertexFormatFloat4", uintptr(mtlVertexFormatFloat4)},
	{"MTLVertexStepFunctionConstant", uintptr(mtlVertexStepFunctionConstant)},
	{"MTLVertexStepFunctionPerVertex", uintptr(mtlVertexStepFunctionPerVertex)},
	{"MTLVertexStepFunctionPerInstance", uintptr(mtlVertexStepFunctionPerInstance)},
	{"MTLBufferLayoutStrideDynamic", mtlBufferLayoutStrideDynamic},
	{"MTLColorWriteMaskNone", uintptr(mtlColorWriteMaskNone)},
	{"MTLColorWriteMaskAlpha", uintptr(mtlColorWriteMaskAlpha)},
	{"MTLColorWriteMaskBlue", uintptr(mtlColorWriteMaskBlue)},
	{"MTLColorWriteMaskGreen", uintptr(mtlColorWriteMaskGreen)},
	{"MTLColorWriteMaskRed", uintptr(mtlColorWriteMaskRed)},
	{"MTLColorWriteMaskAll", uintptr(mtlColorWriteMaskAll)},
	{"MTLBlendFactorZero", uintptr(mtlBlendFactorZero)},
	{"MTLBlendFactorOne", uintptr(mtlBlendFactorOne)},
	{"MTLBlendFactorSourceColor", uintptr(mtlBlendFactorSourceColor)},
	{"MTLBlendFactorOneMinusSourceColor", uintptr(mtlBlendFactorOneMinusSourceColor)},
	{"MTLBlendFactorSourceAlpha", uintptr(mtlBlendFactorSourceAlpha)},
	{"MTLBlendFactorOneMinusSourceAlpha", uintptr(mtlBlendFactorOneMinusSourceAlpha)},
	{"MTLBlendFactorDestinationColor", uintptr(mtlBlendFactorDestinationColor)},
	{"MTLBlendFactorOneMinusDestinationColor", uintptr(mtlBlendFactorOneMinusDestinationColor)},
	{"MTLBlendFactorDestinationAlpha", uintptr(mtlBlendFactorDestinationAlpha)},
	{"MTLBlendFactorOneMinusDestinationAlpha", uintptr(mtlBlendFactorOneMinusDestinationAlpha)},
	{"MTLBlendFactorSourceAlphaSaturated", uintptr(mtlBlendFactorSourceAlphaSaturated)},
	{"MTLBlendFactorBlendColor", uintptr(mtlBlendFactorBlendColor)},
	{"MTLBlendFactorOneMinusBlendColor", uintptr(mtlBlendFactorOneMinusBlendColor)},
	{"MTLBlendFactorBlendAlpha", uintptr(mtlBlendFactorBlendAlpha)},
	{"MTLBlendFactorOneMinusBlendAlpha", uintptr(mtlBlendFactorOneMinusBlendAlpha)},
	{"MTLBlendOperationAdd", uintptr(mtlBlendOperationAdd)},
	{"MTLBlendOperationSubtract", uintptr(mtlBlendOperationSubtract)},
	{"MTLBlendOperationReverseSubtract", uintptr(mtlBlendOperationReverseSubtract)},
	{"MTLBlendOperationMin", uintptr(mtlBlendOperationMin)},
	{"MTLBlendOperationMax", uintptr(mtlBlendOperationMax)},
	{"MTLCompareFunctionNever", uintptr(mtlCompareFunctionNever)},
	{"MTLCompareFunctionLess", uintptr(mtlCompareFunctionLess)},
	{"MTLCompareFunctionEqual", uintptr(mtlCompareFunctionEqual)},
	{"MTLCompareFunctionLessEqual", uintptr(mtlCompareFunctionLessEqual)},
	{"MTLCompareFunctionGreater", uintptr(mtlCompareFunctionGreater)},
	{"MTLCompareFunctionNotEqual", uintptr(mtlCompareFunctionNotEqual)},
	{"MTLCompareFunctionGreaterEqual", uintptr(mtlCompareFunctionGreaterEqual)},
	{"MTLCompareFunctionAlways", uintptr(mtlCompareFunctionAlways)},
	{"MTLStencilOperationKeep", uintptr(mtlStencilOperationKeep)},
	{"MTLStencilOperationZero", uintptr(mtlStencilOperationZero)},
	{"MTLStencilOperationReplace", uintptr(mtlStencilOperationReplace)},
	{"MTLStencilOperationIncrementClamp", uintptr(mtlStencilOperationIncrementClamp)},
	{"MTLStencilOperationDecrementClamp", uintptr(mtlStencilOperationDecrementClamp)},
	{"MTLStencilOperationInvert", uintptr(mtlStencilOperationInvert)},
	{"MTLStencilOperationIncrementWrap", uintptr(mtlStencilOperationIncrementWrap)},
	{"MTLStencilOperationDecrementWrap", uintptr(mtlStencilOperationDecrementWrap)},
	{"MTLCullModeNone", uintptr(mtlCullModeNone)},
	{"MTLCullModeFront", uintptr(mtlCullModeFront)},
	{"MTLCullModeBack", uintptr(mtlCullModeBack)},
	{"MTLWindingClockwise", uintptr(mtlWindingClockwise)},
	{"MTLWindingCounterClockwise", uintptr(mtlWindingCounterClockwise)},
	{"MTLPrimitiveTypePoint", uintptr(mtlPrimitiveTypePoint)},
	{"MTLPrimitiveTypeLine", uintptr(mtlPrimitiveTypeLine)},
	{"MTLPrimitiveTypeLineStrip", uintptr(mtlPrimitiveTypeLineStrip)},
	{"MTLPrimitiveTypeTriangle", uintptr(mtlPrimitiveTypeTriangle)},
	{"MTLPrimitiveTypeTriangleStrip", uintptr(mtlPrimitiveTypeTriangleStrip)},
	{"MTLIndexTypeUInt16", uintptr(mtlIndexTypeUInt16)},
	{"MTLIndexTypeUInt32", uintptr(mtlIndexTypeUInt32)},
	{"MTLSamplerMinMagFilterNearest", uintptr(mtlSamplerMinMagFilterNearest)},
	{"MTLSamplerMinMagFilterLinear", uintptr(mtlSamplerMinMagFilterLinear)},
	{"MTLSamplerMipFilterNotMipmapped", uintptr(mtlSamplerMipFilterNotMipmapped)},
	{"MTLSamplerMipFilterNearest", uintptr(mtlSamplerMipFilterNearest)},
	{"MTLSamplerMipFilterLinear", uintptr(mtlSamplerMipFilterLinear)},
	{"MTLSamplerAddressModeClampToEdge", uintptr(mtlSamplerAddressModeClampToEdge)},
	{"MTLSamplerAddressModeMirrorClampToEdge", uintptr(mtlSamplerAddressModeMirrorClampToEdge)},
	{"MTLSamplerAddressModeRepeat", uintptr(mtlSamplerAddressModeRepeat)},
	{"MTLSamplerAddressModeMirrorRepeat", uintptr(mtlSamplerAddressModeMirrorRepeat)},
	{"MTLSamplerAddressModeClampToZero", uintptr(mtlSamplerAddressModeClampToZero)},
	{"MTLSamplerAddressModeClampToBorderColor", uintptr(mtlSamplerAddressModeClampToBorderColor)},
	{"MTLSamplerBorderColorTransparentBlack", uintptr(mtlSamplerBorderColorTransparentBlack)},
	{"MTLSamplerBorderColorOpaqueBlack", uintptr(mtlSamplerBorderColorOpaqueBlack)},
	{"MTLSamplerBorderColorOpaqueWhite", uintptr(mtlSamplerBorderColorOpaqueWhite)},
	{"MTLLoadActionDontCare", uintptr(mtlLoadActionDontCare)},
	{"MTLLoadActionLoad", uintptr(mtlLoadActionLoad)},
	{"MTLLoadActionClear", uintptr(mtlLoadActionClear)},
	{"MTLStoreActionDontCare", uintptr(mtlStoreActionDontCare)},
	{"MTLStoreActionStore", uintptr(mtlStoreActionStore)},
	{"MTLStorageModeShared", uintptr(mtlStorageModeShared)},
	{"MTLStorageModeManaged", uintptr(mtlStorageModeManaged)},
	{"MTLStorageModePrivate", uintptr(mtlStorageModePrivate)},
	{"MTLResourceCPUCacheModeDefaultCache", uintptr(mtlResourceCPUCacheModeDefaultCache)},
	{"MTLResourceCPUCacheModeWriteCombined", uintptr(mtlResourceCPUCacheModeWriteCombined)},
	{"MTLResourceStorageModeShared", uintptr(mtlResourceStorageModeShared)},
	{"MTLResourceStorageModeManaged", uintptr(mtlResourceStorageModeManaged)},
	{"MTLResourceStorageModePrivate", uintptr(mtlResourceStorageModePrivate)},
	{"MTLResourceHazardTrackingModeUntracked", uintptr(mtlResourceHazardTrackingModeUntracked)},
	{"MTLTextureUsageUnknown", uintptr(mtlTextureUsageUnknown)},
	{"MTLTextureUsageShaderRead", uintptr(mtlTextureUsageShaderRead)},
	{"MTLTextureUsageShaderWrite", uintptr(mtlTextureUsageShaderWrite)},
	{"MTLTextureUsageRenderTarget", uintptr(mtlTextureUsageRenderTarget)},
	{"MTLTextureUsagePixelFormatView", uintptr(mtlTextureUsagePixelFormatView)},
	{"MTLBlitOptionNone", uintptr(mtlBlitOptionNone)},
	{"MTLBlitOptionDepthFromDepthStencil", uintptr(mtlBlitOptionDepthFromDepthStencil)},
	{"MTLBlitOptionStencilFromDepthStencil", uintptr(mtlBlitOptionStencilFromDepthStencil)},
	{"MTLCommandBufferStatusNotEnqueued", uintptr(mtlCommandBufferStatusNotEnqueued)},
	{"MTLCommandBufferStatusEnqueued", uintptr(mtlCommandBufferStatusEnqueued)},
	{"MTLCommandBufferStatusCommitted", uintptr(mtlCommandBufferStatusCommitted)},
	{"MTLCommandBufferStatusScheduled", uintptr(mtlCommandBufferStatusScheduled)},
	{"MTLCommandBufferStatusCompleted", uintptr(mtlCommandBufferStatusCompleted)},
	{"MTLCommandBufferStatusError", uintptr(mtlCommandBufferStatusError)},
	{"MTLCommandBufferErrorNone", mtlCommandBufferErrorNone},
	{"MTLCommandBufferErrorInternal", mtlCommandBufferErrorInternal},
	{"MTLCommandBufferErrorTimeout", mtlCommandBufferErrorTimeout},
	{"MTLCommandBufferErrorPageFault", mtlCommandBufferErrorPageFault},
	{"MTLCommandBufferErrorAccessRevoked", mtlCommandBufferErrorAccessRevoked},
	{"MTLCommandBufferErrorNotPermitted", mtlCommandBufferErrorNotPermitted},
	{"MTLCommandBufferErrorOutOfMemory", mtlCommandBufferErrorOutOfMemory},
	{"MTLCommandBufferErrorInvalidResource", mtlCommandBufferErrorInvalidResource},
	{"MTLCommandBufferErrorMemoryless", mtlCommandBufferErrorMemoryless},
	{"MTLCommandBufferErrorDeviceRemoved", mtlCommandBufferErrorDeviceRemoved},
	{"MTLCommandBufferErrorStackOverflow", mtlCommandBufferErrorStackOverflow},
	{"MTLLibraryErrorUnsupported", mtlLibraryErrorUnsupported},
	{"MTLLibraryErrorInternal", mtlLibraryErrorInternal},
	{"MTLLibraryErrorCompileFailure", mtlLibraryErrorCompileFailure},
	{"MTLLibraryErrorCompileWarning", mtlLibraryErrorCompileWarning},
	{"MTLLibraryErrorFunctionNotFound", mtlLibraryErrorFunctionNotFound},
	{"MTLLibraryErrorFileNotFound", mtlLibraryErrorFileNotFound},
	{"MTLLanguageVersion2_1", mtlLanguageVersion2_1},
	{"MTLMathModeSafe", mtlMathModeSafe},
	{"MTLMathModeRelaxed", mtlMathModeRelaxed},
	{"MTLMathModeFast", mtlMathModeFast},
	{"MTLMathFloatingPointFunctionsFast", mtlMathFloatingPointFunctionsFast},
	{"MTLMathFloatingPointFunctionsPrecise", mtlMathFloatingPointFunctionsPrecise},
	{"NSUTF8StringEncoding", nsUTF8StringEncoding},
	{"sizeof(MTLViewport)", unsafe.Sizeof(mtlViewport{})},
	{"sizeof(MTLScissorRect)", unsafe.Sizeof(mtlScissorRect{})},
	{"sizeof(MTLClearColor)", unsafe.Sizeof(mtlClearColor{})},
	{"sizeof(MTLOrigin)", unsafe.Sizeof(mtlOrigin{})},
	{"sizeof(MTLSize)", unsafe.Sizeof(mtlSize{})},
	{"sizeof(MTLRegion)", unsafe.Sizeof(mtlRegion{})},
	{"sizeof(NSRange)", unsafe.Sizeof(nsRange{})},
	{"sizeof(MTLTextureSwizzleChannels)", unsafe.Sizeof(mtlTextureSwizzleChannels{})},
}

// TestConstantsMatchSDK compiles one static_assert for each constant of the package against the Metal
// headers of the installed macOS SDK, so the compiler of Apple checks every value. It needs the command
// line tools of Xcode and skips without them.
func TestConstantsMatchSDK(t *testing.T) {
	clang := func(src string) ([]byte, error) {
		cmd := exec.Command("xcrun", "--sdk", "macosx", "clang", "-fsyntax-only", "-x", "objective-c++",
			"-std=c++17", "-Wno-deprecated-declarations", "-")
		cmd.Stdin = strings.NewReader(src)
		return cmd.CombinedOutput()
	}
	const header = "#import <Metal/Metal.h>\n"
	if out, err := clang(header); err != nil {
		t.Skipf("no compiler with the macOS SDK: %v\n%s", err, out)
	}
	var src strings.Builder
	src.WriteString(header)
	for _, c := range sdkConstants {
		fmt.Fprintf(&src, "static_assert((unsigned long)(%s) == %dUL, \"%s is not %d\");\n", c.name, c.value, c.name, c.value)
	}
	if out, err := clang(src.String()); err != nil {
		t.Fatalf("the constants differ from the SDK: %v\n%s", err, out)
	}
	t.Logf("%d constants match the SDK", len(sdkConstants))
}

// TestErrorDomains compares the domain constants with the strings that Metal exports.
func TestErrorDomains(t *testing.T) {
	newFixture(t)
	lib, err := purego.Dlopen(metalFramework, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct{ symbol, want string }{
		{"MTLLibraryErrorDomain", mtlLibraryErrorDomain},
		{"MTLCommandBufferErrorDomain", mtlCommandBufferErrorDomain},
	} {
		addr, err := purego.Dlsym(lib, d.symbol)
		if err != nil {
			t.Fatal(err)
		}
		// The symbol is a variable that holds an NSString.
		if got := goString(*(*objc.ID)(ptrOf(addr))); got != d.want {
			t.Errorf("%s = %q, want %q", d.symbol, got, d.want)
		}
	}
}

// TestStrings converts text to an NSString and back.
func TestStrings(t *testing.T) {
	newFixture(t)
	for _, s := range []string{"", "plain", "héllo wörld", "한글 텍스트", "nul\x00inside", strings.Repeat("long ", 4000)} {
		str := nsString(s)
		if str == 0 {
			t.Errorf("nsString(%q) = nil", s)
			continue
		}
		if n := msgSend(str, selLength); int(n) != len([]rune(s)) {
			t.Errorf("nsString(%.20q) has %d characters, want %d", s, n, len([]rune(s)))
		}
		if got := goString(str); got != s {
			t.Errorf("goString(nsString(%.20q)) = %.20q", s, got)
		}
		release(str)
	}
	if str := nsString("bad \xff utf-8"); str != 0 {
		t.Errorf("nsString of invalid UTF-8 = %#x, want nil", str)
		release(str)
	}
	if got := goString(0); got != "" {
		t.Errorf("goString(nil) = %q", got)
	}
	if nsErrorInfo(0) != nil {
		t.Error("nsErrorInfo(nil) is not nil")
	}
	var e *mtlError
	if e.Error() != "<nil>" {
		t.Errorf("the error text of a nil mtlError is %q", e.Error())
	}
}

// TestFloatSenders checks the senders of floating-point arguments against the getters of two descriptors.
func TestFloatSenders(t *testing.T) {
	newFixture(t)
	var (
		getFloat32 func(id objc.ID, sel objc.SEL) float32
		getFloat64 func(id objc.ID, sel objc.SEL) float64
	)
	purego.RegisterFunc(&getFloat32, objcMsgSend)
	purego.RegisterFunc(&getFloat64, objcMsgSend)

	sd := objc.ID(msgSend(objc.ID(classMTLSamplerDescriptor), selNew))
	defer release(sd)
	sendFloat32(sd, selSetLodMinClamp, 1.5)
	sendFloat32(sd, selSetLodMaxClamp, 7.25)
	if got := getFloat32(sd, objc.RegisterName("lodMinClamp")); got != 1.5 {
		t.Errorf("lodMinClamp = %v, want 1.5", got)
	}
	if got := getFloat32(sd, objc.RegisterName("lodMaxClamp")); got != 7.25 {
		t.Errorf("lodMaxClamp = %v, want 7.25", got)
	}

	rpd := objc.ID(msgSend(objc.ID(classMTLRenderPassDescriptor), selNew))
	defer release(rpd)
	depth := objc.ID(msgSend(rpd, selDepthAttachment))
	setClearDepth(depth, 0.123456789)
	if got := getFloat64(depth, objc.RegisterName("clearDepth")); got != 0.123456789 {
		t.Errorf("clearDepth = %v, want 0.123456789", got)
	}
}

// TestCompileErrors checks the error of a compile and of a link that fail.
func TestCompileErrors(t *testing.T) {
	f := newFixture(t)

	lib, merr := f.dev.newLibraryWithSource("this is not a shader", true, true)
	if merr == nil {
		lib.release()
		t.Fatal("a wrong shader compiled")
	}
	if lib.id != 0 {
		t.Error("a failed compile returned a library")
	}
	if merr.domain != mtlLibraryErrorDomain || merr.code != mtlLibraryErrorCompileFailure {
		t.Errorf("the error is (%s, %d), want (%s, %d)", merr.domain, merr.code, mtlLibraryErrorDomain, mtlLibraryErrorCompileFailure)
	}
	if !strings.Contains(merr.message, "error") {
		t.Errorf("the message has no compiler error: %q", merr.message)
	}
	if !strings.Contains(merr.Error(), merr.message) || !strings.Contains(merr.Error(), merr.domain) {
		t.Errorf("Error() = %q", merr.Error())
	}

	lib, merr = f.dev.newLibraryWithSource("// \xff", true, true)
	if merr == nil || merr.domain != errorDomainPackage || lib.id != 0 {
		t.Errorf("a source of invalid UTF-8 returned (%#x, %v)", lib.id, merr)
	}

	// A compile with a warning returns the library and no error.
	lib, merr = f.dev.newLibraryWithSource(`
#include <metal_stdlib>
using namespace metal;
fragment float4 warn_fs() { int unused; return float4(0.0); }`, true, true)
	if merr != nil || lib.id == 0 {
		t.Fatalf("a shader with a warning returned (%#x, %v)", lib.id, merr)
	}
	defer lib.release()
	if fn := lib.newFunctionWithName("missing"); fn.id != 0 {
		t.Error("the library has a function that it does not define")
		fn.release()
	}
	if fn := lib.newFunctionWithName("bad \xff"); fn.id != 0 {
		t.Error("the library has a function of an invalid name")
		fn.release()
	}

	// A fragment function that reads a color the vertex function does not write does not link.
	bad := f.library(`
#include <metal_stdlib>
using namespace metal;
struct A { float4 position [[position]]; };
struct B { float4 position [[position]]; float4 color [[user(missing)]]; };
vertex A link_vs(uint vid [[vertex_id]]) { A o; o.position = float4(0.0); return o; }
fragment float4 link_fs(B in [[stage_in]]) { return in.color; }`, true)
	state, merr := f.dev.newRenderPipelineState(&mtlRenderPipelineDescriptor{
		vertexFunction:   f.function(bad, "link_vs"),
		fragmentFunction: f.function(bad, "link_fs"),
		colorAttachment:  opaque(mtlPixelFormatRGBA8Unorm),
	})
	if merr == nil {
		state.release()
		t.Fatal("functions that do not match linked")
	}
	if state.id != 0 || merr.domain == "" || merr.message == "" {
		t.Errorf("the link returned (%#x, %+v)", state.id, merr)
	}
	t.Logf("link error: %v", merr)
}

// TestClearValues checks the clear color of four doubles, the clear depth of one double, and the clear
// stencil of a 32-bit integer.
func TestClearValues(t *testing.T) {
	f := newFixture(t)
	const w, h = 4, 3
	color := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	ds := f.texture(w, h, mtlPixelFormatDepth32Float_Stencil8, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	f.render(&mtlRenderPassDescriptor{
		color:        mtlRenderPassAttachment{texture: color, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearColor:   mtlClearColor{red: 0.2, green: 0.4, blue: 0.6, alpha: 0.8},
		depth:        mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearDepth:   0.375,
		stencil:      mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearStencil: 0xA5,
	}, nil)

	if got, want := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone), bytes.Repeat([]byte{51, 102, 153, 204}, w*h); !bytes.Equal(got, want) {
		t.Errorf("clear color: got % d, want % d", got, want)
	}
	for i, d := range floats(f.read(ds, 0, 0, w, h, 4, mtlBlitOptionDepthFromDepthStencil)) {
		if d != 0.375 {
			t.Errorf("clear depth: texel %d is %v, want 0.375", i, d)
		}
	}
	if got, want := f.read(ds, 0, 0, w, h, 1, mtlBlitOptionStencilFromDepthStencil), bytes.Repeat([]byte{0xA5}, w*h); !bytes.Equal(got, want) {
		t.Errorf("clear stencil: got % x, want % x", got, want)
	}

	// A second pass that loads keeps the color and clears only what it names.
	f.render(&mtlRenderPassDescriptor{
		color:      mtlRenderPassAttachment{texture: color, loadAction: mtlLoadActionLoad, storeAction: mtlStoreActionStore},
		depth:      mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearDepth: 1,
		stencil:    mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionLoad, storeAction: mtlStoreActionStore},
	}, nil)
	if got, want := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone), bytes.Repeat([]byte{51, 102, 153, 204}, w*h); !bytes.Equal(got, want) {
		t.Errorf("loaded color: got % d, want % d", got, want)
	}
	for i, d := range floats(f.read(ds, 0, 0, w, h, 4, mtlBlitOptionDepthFromDepthStencil)) {
		if d != 1 {
			t.Errorf("second clear depth: texel %d is %v, want 1", i, d)
		}
	}
	if got, want := f.read(ds, 0, 0, w, h, 1, mtlBlitOptionStencilFromDepthStencil), bytes.Repeat([]byte{0xA5}, w*h); !bytes.Equal(got, want) {
		t.Errorf("loaded stencil: got % x, want % x", got, want)
	}
}

// painted returns the image of w by h texels with the color in the rectangle and zeros around it.
func painted(w, h, x0, y0, x1, y1 int, color [4]byte) []byte {
	img := make([]byte, w*h*4)
	for y := max(y0, 0); y < min(y1, h); y++ {
		for x := max(x0, 0); x < min(x1, w); x++ {
			copy(img[(y*w+x)*4:], color[:])
		}
	}
	return img
}

// dump formats an image of RGBA8 texels, one row a line.
func dump(img []byte, w int) string {
	var b strings.Builder
	for i := 0; i+4 <= len(img); i += 4 {
		if i%(w*4) == 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, " %02x%02x%02x%02x", img[i], img[i+1], img[i+2], img[i+3])
	}
	return b.String()
}

// TestViewport checks the six doubles of a viewport: an origin left of and above the target, a size past
// the target, and the depth range.
func TestViewport(t *testing.T) {
	f := newFixture(t)
	const w, h = 8, 8
	color := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	ds := f.texture(w, h, mtlPixelFormatDepth32Float_Stencil8, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	pso := f.quadPipeline("color_fs", opaque(mtlPixelFormatRGBA8Unorm), true)
	always := f.depthStencil(&mtlDepthStencilDescriptor{depthCompareFunction: mtlCompareFunctionAlways, depthWriteEnabled: true})
	// The clip depth 0.25 lands at znear + 0.25 * (zfar - znear), which differs when the two swap.
	params := f.buffer(quadParams([4]float32{1, 0, 0, 1}, 0.25))

	for _, c := range []struct {
		name           string
		vp             mtlViewport
		x0, y0, x1, y1 int
		depth          float32
	}{
		{"whole target", mtlViewport{originX: 0, originY: 0, width: 8, height: 8, znear: 0, zfar: 1}, 0, 0, 8, 8, 0.25},
		{"negative origin", mtlViewport{originX: -2, originY: -3, width: 6, height: 7, znear: 0.125, zfar: 0.625}, -2, -3, 4, 4, 0.25},
		{"past the target", mtlViewport{originX: 5, originY: 6, width: 100, height: 200, znear: 0.5, zfar: 1}, 5, 6, 105, 206, 0.625},
		{"inside", mtlViewport{originX: 1, originY: 2, width: 4, height: 3, znear: 0.75, zfar: 0.25}, 1, 2, 5, 5, 0.625},
	} {
		f.render(&mtlRenderPassDescriptor{
			color:   mtlRenderPassAttachment{texture: color, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
			depth:   mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
			stencil: mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setDepthStencilState(always)
			enc.setViewport(c.vp)
			drawQuad(enc, params)
		})
		want := painted(w, h, c.x0, c.y0, c.x1, c.y1, [4]byte{255, 0, 0, 255})
		if got := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
			t.Errorf("%s: color: got%s\nwant%s", c.name, dump(got, w), dump(want, w))
		}
		depth := floats(f.read(ds, 0, 0, w, h, 4, mtlBlitOptionDepthFromDepthStencil))
		for i, d := range depth {
			wantDepth := float32(0)
			if want[4*i] != 0 {
				wantDepth = c.depth
			}
			if math.Abs(float64(d-wantDepth)) > 1e-6 {
				t.Errorf("%s: depth of texel (%d, %d) is %v, want %v", c.name, i%w, i/w, d, wantDepth)
			}
		}
	}
}

// TestScissorRect checks the four integers of a scissor.
func TestScissorRect(t *testing.T) {
	f := newFixture(t)
	const w, h = 8, 8
	color := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	pso := f.quadPipeline("color_fs", opaque(mtlPixelFormatRGBA8Unorm), false)
	params := f.buffer(quadParams([4]float32{0, 1, 0, 1}, 0))
	for _, r := range []mtlScissorRect{
		{x: 1, y: 2, width: 3, height: 4},
		{x: 0, y: 0, width: 8, height: 8},
		{x: 7, y: 0, width: 1, height: 8},
		{x: 2, y: 6, width: 5, height: 1},
	} {
		f.render(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: color, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setScissorRect(r)
			drawQuad(enc, params)
		})
		want := painted(w, h, int(r.x), int(r.y), int(r.x+r.width), int(r.y+r.height), [4]byte{0, 255, 0, 255})
		if got := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
			t.Errorf("scissor %+v: got%s\nwant%s", r, dump(got, w), dump(want, w))
		}
	}
}

// TestBlendColorAndStencilReference checks the four floats of a blend color, the stencil references, the
// winding, the cull mode, and the write mask.
func TestBlendColorAndStencilReference(t *testing.T) {
	f := newFixture(t)
	const w, h = 2, 2
	color := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	ds := f.texture(w, h, mtlPixelFormatDepth32Float_Stencil8, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	pass := &mtlRenderPassDescriptor{
		color:   mtlRenderPassAttachment{texture: color, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		depth:   mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		stencil: mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
	}
	white := f.buffer(quadParams([4]float32{1, 1, 1, 1}, 0))

	// The source times the blend color is the blend color.
	blend := opaque(mtlPixelFormatRGBA8Unorm)
	blend.blendingEnabled = true
	blend.sourceRGBBlendFactor = mtlBlendFactorBlendColor
	blend.sourceAlphaBlendFactor = mtlBlendFactorBlendAlpha
	blended := f.quadPipeline("color_fs", blend, true)
	replace := &mtlStencilDescriptor{
		stencilCompareFunction:    mtlCompareFunctionAlways,
		depthStencilPassOperation: mtlStencilOperationReplace,
		readMask:                  0xFF,
		writeMask:                 0xFF,
	}
	stencil := f.depthStencil(&mtlDepthStencilDescriptor{
		depthCompareFunction: mtlCompareFunctionAlways,
		frontFaceStencil:     replace,
		backFaceStencil:      replace,
	})
	f.render(pass, func(enc mtlRenderCommandEncoder) {
		enc.setRenderPipelineState(blended)
		enc.setDepthStencilState(stencil)
		enc.setBlendColor(0.2, 0.4, 0.6, 0.8)
		enc.setStencilReferenceValue(0xA5)
		drawQuad(enc, white)
	})
	if got, want := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone), bytes.Repeat([]byte{51, 102, 153, 204}, w*h); !bytes.Equal(got, want) {
		t.Errorf("blend color: got % d, want % d", got, want)
	}
	if got, want := f.read(ds, 0, 0, w, h, 1, mtlBlitOptionStencilFromDepthStencil), bytes.Repeat([]byte{0xA5}, w*h); !bytes.Equal(got, want) {
		t.Errorf("stencil reference: got % x, want % x", got, want)
	}

	// The reference of the front faces and of the back faces: the quad is one or the other, and the
	// winding swaps them.
	var refs [2]byte
	for i, winding := range []mtlWinding{mtlWindingClockwise, mtlWindingCounterClockwise} {
		f.render(pass, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(blended)
			enc.setDepthStencilState(stencil)
			enc.setBlendColor(1, 1, 1, 1)
			enc.setFrontFacingWinding(winding)
			enc.setStencilReferenceValues(0x11, 0x22)
			drawQuad(enc, white)
		})
		got := f.read(ds, 0, 0, w, h, 1, mtlBlitOptionStencilFromDepthStencil)
		if !bytes.Equal(got, bytes.Repeat(got[:1], w*h)) {
			t.Fatalf("winding %d: the stencil is not uniform: % x", winding, got)
		}
		refs[i] = got[0]
	}
	if !(refs == [2]byte{0x11, 0x22} || refs == [2]byte{0x22, 0x11}) {
		t.Errorf("the stencil references of the two windings are % x, want 11 and 22", refs)
	}
	// The winding whose quad is a front face draws nothing when front faces are culled.
	front := mtlWindingClockwise
	if refs[1] == 0x11 {
		front = mtlWindingCounterClockwise
	}
	for _, c := range []struct {
		cull  mtlCullMode
		drawn bool
	}{{mtlCullModeNone, true}, {mtlCullModeFront, false}, {mtlCullModeBack, true}} {
		f.render(pass, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(blended)
			enc.setDepthStencilState(stencil)
			enc.setBlendColor(1, 1, 1, 1)
			enc.setFrontFacingWinding(front)
			enc.setCullMode(c.cull)
			drawQuad(enc, white)
		})
		want := make([]byte, w*h*4)
		if c.drawn {
			want = bytes.Repeat([]byte{255, 255, 255, 255}, w*h)
		}
		if got := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
			t.Errorf("cull mode %d: got % d, want % d", c.cull, got, want)
		}
	}

	// The write mask: red is bit 3 and alpha is bit 0.
	for _, c := range []struct {
		mask mtlColorWriteMask
		want [4]byte
	}{
		{mtlColorWriteMaskRed, [4]byte{255, 0, 0, 0}},
		{mtlColorWriteMaskGreen, [4]byte{0, 255, 0, 0}},
		{mtlColorWriteMaskBlue, [4]byte{0, 0, 255, 0}},
		{mtlColorWriteMaskAlpha, [4]byte{0, 0, 0, 255}},
		{mtlColorWriteMaskRed | mtlColorWriteMaskAlpha, [4]byte{255, 0, 0, 255}},
		{mtlColorWriteMaskNone, [4]byte{0, 0, 0, 0}},
	} {
		masked := opaque(mtlPixelFormatRGBA8Unorm)
		masked.writeMask = c.mask
		pso := f.quadPipeline("color_fs", masked, false)
		f.render(&mtlRenderPassDescriptor{color: pass.color}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			drawQuad(enc, white)
		})
		if got, want := f.read(color, 0, 0, w, h, 4, mtlBlitOptionNone), bytes.Repeat(c.want[:], w*h); !bytes.Equal(got, want) {
			t.Errorf("write mask %d: got % d, want % d", c.mask, got, want)
		}
	}
}

// texel returns the color of the texel (x, y) of the test pattern, different for every texel.
func texel(x, y int) [4]byte {
	return [4]byte{byte(1 + x + 16*y), byte(100 + x), byte(200 + y), 255}
}

// pattern returns rows of bytesPerRow bytes with the test pattern of w by h texels from (x0, y0). The
// bytes of a row after its texels are 0xEE, which no texel has.
func pattern(x0, y0, w, h, bytesPerRow int) []byte {
	p := bytes.Repeat([]byte{0xEE}, bytesPerRow*h)
	for y := range h {
		for x := range w {
			c := texel(x0+x, y0+y)
			copy(p[y*bytesPerRow+x*4:], c[:])
		}
	}
	return p
}

// TestBlitCopies checks the origin and the size of the copies in both directions between a buffer and a
// texture and between two textures, the range of fillBuffer, and the copy between buffers.
func TestBlitCopies(t *testing.T) {
	f := newFixture(t)
	const w, h = 8, 8
	usage := mtlTextureUsageRenderTarget | mtlTextureUsageShaderRead
	a := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, usage)
	b := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, usage)
	for _, tex := range []mtlTexture{a, b} {
		f.render(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: tex, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, nil)
	}

	// Buffer to texture: 3 by 2 texels in rows of 16 bytes from byte 16, to the texel (2, 5).
	const srcOffset, srcRow = 16, 16
	src := f.buffer(append(bytes.Repeat([]byte{0xDD}, srcOffset), pattern(0, 0, 3, 2, srcRow)...))
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromBufferToTexture(src, srcOffset, srcRow, 2*srcRow, mtlSize{width: 3, height: 2, depth: 1}, a, mtlOrigin{x: 2, y: 5})
	})
	want := make([]byte, w*h*4)
	for y := range 2 {
		for x := range 3 {
			c := texel(x, y)
			copy(want[((5+y)*w+2+x)*4:], c[:])
		}
	}
	if got := f.read(a, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
		t.Errorf("buffer to texture: got%s\nwant%s", dump(got, w), dump(want, w))
	}

	// Texture to buffer: 2 by 2 texels from (3, 5), to rows of 12 bytes from byte 8.
	const dstOffset, dstRow = 8, 12
	dst := f.buffer(bytes.Repeat([]byte{0xCC}, dstOffset+2*dstRow))
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromTextureToBuffer(a, mtlOrigin{x: 3, y: 5}, mtlSize{width: 2, height: 2, depth: 1}, dst, dstOffset, dstRow, 2*dstRow)
	})
	wantBuf := bytes.Repeat([]byte{0xCC}, dstOffset+2*dstRow)
	for y := range 2 {
		for x := range 2 {
			c := texel(1+x, y)
			copy(wantBuf[dstOffset+y*dstRow+x*4:], c[:])
		}
	}
	if got := dst.bytes(); !bytes.Equal(got, wantBuf) {
		t.Errorf("texture to buffer:\n got % x\nwant % x", got, wantBuf)
	}

	// Texture to texture: 3 by 2 texels from (2, 5) of a to (4, 1) of b.
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromTextureToTexture(a, mtlOrigin{x: 2, y: 5}, mtlSize{width: 3, height: 2, depth: 1}, b, mtlOrigin{x: 4, y: 1})
	})
	want = make([]byte, w*h*4)
	for y := range 2 {
		for x := range 3 {
			c := texel(x, y)
			copy(want[((1+y)*w+4+x)*4:], c[:])
		}
	}
	if got := f.read(b, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
		t.Errorf("texture to texture: got%s\nwant%s", dump(got, w), dump(want, w))
	}

	// The depth and the stencil of one texture, each from a buffer of its own.
	ds := f.texture(4, 2, mtlPixelFormatDepth32Float_Stencil8, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	f.render(&mtlRenderPassDescriptor{
		depth:   mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		stencil: mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
	}, nil)
	depths := make([]byte, 2*4)
	binary.LittleEndian.PutUint32(depths[0:], math.Float32bits(0.25))
	binary.LittleEndian.PutUint32(depths[4:], math.Float32bits(0.75))
	depthSrc, stencilSrc := f.buffer(depths), f.buffer([]byte{0x12, 0x34})
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromBufferToTextureWithOptions(depthSrc, 0, 8, 8, mtlSize{width: 2, height: 1, depth: 1}, ds, mtlOrigin{x: 1, y: 1}, mtlBlitOptionDepthFromDepthStencil)
		enc.copyFromBufferToTextureWithOptions(stencilSrc, 0, 2, 2, mtlSize{width: 2, height: 1, depth: 1}, ds, mtlOrigin{x: 2, y: 0}, mtlBlitOptionStencilFromDepthStencil)
	})
	if got, want := floats(f.read(ds, 0, 0, 4, 2, 4, mtlBlitOptionDepthFromDepthStencil)), []float32{0, 0, 0, 0, 0, 0.25, 0.75, 0}; !equalFloats(got, want) {
		t.Errorf("depth from a buffer: got %v, want %v", got, want)
	}
	if got, want := f.read(ds, 0, 0, 4, 2, 1, mtlBlitOptionStencilFromDepthStencil), []byte{0, 0, 0x12, 0x34, 0, 0, 0, 0}; !bytes.Equal(got, want) {
		t.Errorf("stencil from a buffer: got % x, want % x", got, want)
	}

	// fillBuffer and the copy between buffers.
	filled := f.buffer(make([]byte, 64))
	copied := f.buffer(make([]byte, 64))
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.fillBuffer(filled, nsRange{location: 8, length: 20}, 0xAB)
		enc.copyFromBufferToBuffer(filled, 4, copied, 40, 12)
	})
	wantFill := make([]byte, 64)
	copy(wantFill[8:28], bytes.Repeat([]byte{0xAB}, 20))
	if got := filled.bytes(); !bytes.Equal(got, wantFill) {
		t.Errorf("fillBuffer:\n got % x\nwant % x", got, wantFill)
	}
	wantCopy := make([]byte, 64)
	copy(wantCopy[40:52], wantFill[4:16])
	if got := copied.bytes(); !bytes.Equal(got, wantCopy) {
		t.Errorf("copyFromBufferToBuffer:\n got % x\nwant % x", got, wantCopy)
	}
}

func equalFloats(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestTextureRegion checks the region of replaceRegion and of getBytes against copies of the GPU.
func TestTextureRegion(t *testing.T) {
	f := newFixture(t)
	const w, h = 8, 8
	// A GPU with memory of its own has no shared texture: the CPU reaches a managed one.
	mode := mtlStorageModeShared
	if !f.dev.hasUnifiedMemory() {
		mode = mtlStorageModeManaged
	}
	tex := f.texture(w, h, mtlPixelFormatRGBA8Unorm, mode, mtlTextureUsageShaderRead)
	if err := tex.replaceRegion(mtlRegion2D(0, 0, w, h), make([]byte, w*h*4), w*4); err != nil {
		t.Fatal(err)
	}
	// 3 by 4 texels in rows of 16 bytes to the texel (1, 2).
	if err := tex.replaceRegion(mtlRegion2D(1, 2, 3, 4), pattern(1, 2, 3, 4, 16), 16); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, w*h*4)
	for y := 2; y < 6; y++ {
		for x := 1; x < 4; x++ {
			c := texel(x, y)
			copy(want[(y*w+x)*4:], c[:])
		}
	}
	if got := f.read(tex, 0, 0, w, h, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
		t.Errorf("replaceRegion: got%s\nwant%s", dump(got, w), dump(want, w))
	}

	// The GPU writes the texel (6, 7), and getBytes reads 2 by 3 texels and that one.
	one := f.buffer([]byte{9, 8, 7, 6})
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromBufferToTexture(one, 0, 4, 4, mtlSize{width: 1, height: 1, depth: 1}, tex, mtlOrigin{x: 6, y: 7})
		if mode == mtlStorageModeManaged {
			enc.synchronizeTexture(tex)
		}
	})
	got := bytes.Repeat([]byte{0xEE}, 3*12)
	if err := tex.getBytes(got, 12, mtlRegion2D(2, 3, 2, 3)); err != nil {
		t.Fatal(err)
	}
	if want := pattern(2, 3, 2, 3, 12); !bytes.Equal(got, want) {
		t.Errorf("getBytes:\n got % x\nwant % x", got, want)
	}
	got = make([]byte, 4)
	if err := tex.getBytes(got, 4, mtlRegion2D(6, 7, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if want := []byte{9, 8, 7, 6}; !bytes.Equal(got, want) {
		t.Errorf("getBytes of the texel of the GPU: got % d, want % d", got, want)
	}

	if err := tex.replaceRegion(mtlRegion2D(0, 0, 2, 2), make([]byte, 15), 8); err == nil {
		t.Error("replaceRegion took a slice that is too short")
	}
	if err := tex.getBytes(make([]byte, 15), 8, mtlRegion2D(0, 0, 2, 2)); err == nil {
		t.Error("getBytes took a slice that is too short")
	}
}

// TestSampler checks the address modes and the border color of a sampler state.
func TestSampler(t *testing.T) {
	f := newFixture(t)
	// Two by two texels: red, green, blue, and gray.
	tex := f.texture(2, 2, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageShaderRead)
	src := f.buffer([]byte{
		255, 0, 0, 255, 0, 255, 0, 255,
		0, 0, 255, 255, 128, 128, 128, 255,
	})
	f.blit(func(enc mtlBlitCommandEncoder) {
		enc.copyFromBufferToTexture(src, 0, 8, 16, mtlSize{width: 2, height: 2, depth: 1}, tex, mtlOrigin{})
	})
	target := f.texture(1, 1, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	pso := f.quadPipeline("sample_at_fs", opaque(mtlPixelFormatRGBA8Unorm), false)

	border := func(c mtlSamplerBorderColor) *mtlSamplerDescriptor {
		return &mtlSamplerDescriptor{
			sAddressMode: mtlSamplerAddressModeClampToBorderColor,
			tAddressMode: mtlSamplerAddressModeClampToBorderColor,
			rAddressMode: mtlSamplerAddressModeClampToBorderColor,
			borderColor:  c,
		}
	}
	for _, c := range []struct {
		name string
		desc *mtlSamplerDescriptor
		u, v float32
		want [4]byte
	}{
		{"inside", &mtlSamplerDescriptor{}, 0.75, 0.25, [4]byte{0, 255, 0, 255}},
		{"clamp to edge", &mtlSamplerDescriptor{}, -0.75, 1.75, [4]byte{0, 0, 255, 255}},
		{"repeat", &mtlSamplerDescriptor{sAddressMode: mtlSamplerAddressModeRepeat, tAddressMode: mtlSamplerAddressModeRepeat}, 1.25, 1.75, [4]byte{0, 0, 255, 255}},
		{"mirror repeat", &mtlSamplerDescriptor{sAddressMode: mtlSamplerAddressModeMirrorRepeat, tAddressMode: mtlSamplerAddressModeMirrorRepeat}, 1.25, 0.25, [4]byte{0, 255, 0, 255}},
		{"transparent border", border(mtlSamplerBorderColorTransparentBlack), -0.5, 0.5, [4]byte{0, 0, 0, 0}},
		{"black border", border(mtlSamplerBorderColorOpaqueBlack), -0.5, 0.5, [4]byte{0, 0, 0, 255}},
		{"white border", border(mtlSamplerBorderColorOpaqueWhite), 0.5, 1.5, [4]byte{255, 255, 255, 255}},
		{"linear", &mtlSamplerDescriptor{minFilter: mtlSamplerMinMagFilterLinear, magFilter: mtlSamplerMinMagFilterLinear, lodMaxClamp: 1000, maxAnisotropy: 1}, 0.5, 0.25, [4]byte{128, 128, 0, 255}},
	} {
		sampler := f.sampler(c.desc)
		params := f.buffer(quadParams([4]float32{c.u, c.v, 0, 0}, 0))
		f.render(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setFragmentTexture(tex, 0)
			enc.setFragmentSamplerState(sampler, 0)
			drawQuad(enc, params)
		})
		got := f.read(target, 0, 0, 1, 1, 4, mtlBlitOptionNone)
		for i := range got {
			if d := int(got[i]) - int(c.want[i]); d < -1 || d > 1 {
				t.Errorf("%s: got % d, want % d", c.name, got, c.want)
				break
			}
		}
	}
}

// mathMSL writes values that fast math breaks. The operands come from a buffer, so the compiler cannot
// fold them.
const mathMSL = `
#include <metal_stdlib>
using namespace metal;

struct MathParams {
    float zero;
    float inf;
    float nan;
    float one;
};

struct MathOut {
    float4 position [[position]];
};

vertex MathOut math_vs(uint vid [[vertex_id]]) {
    const float2 corners[6] = {
        float2(-1.0, -1.0), float2(1.0, -1.0), float2(-1.0, 1.0),
        float2(-1.0, 1.0), float2(1.0, -1.0), float2(1.0, 1.0),
    };
    MathOut o;
    o.position = float4(corners[vid], 0.0, 1.0);
    return o;
}

fragment float4 math_fs(MathOut in [[stage_in]], constant MathParams& p [[buffer(0)]]) {
    float product = p.zero * p.inf;            // NaN in IEEE 754
    float equal = (p.nan == p.nan) ? 1.0 : 0.0; // 0 in IEEE 754
    float differ = (p.nan != p.nan) ? 1.0 : 0.0; // 1 in IEEE 754
    return float4(product, equal, differ, p.inf * p.one);
}
`

// TestSafeMath checks that a library compiled with safeMath keeps IEEE 754 arithmetic on the GPU: NaN
// differs from NaN, and 0 times infinity is NaN.
func TestSafeMath(t *testing.T) {
	f := newFixture(t)
	target := f.texture(2, 2, mtlPixelFormatRGBA16Float, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	params := make([]byte, 16)
	binary.LittleEndian.PutUint32(params[0:], math.Float32bits(0))
	binary.LittleEndian.PutUint32(params[4:], math.Float32bits(float32(math.Inf(1))))
	binary.LittleEndian.PutUint32(params[8:], math.Float32bits(float32(math.NaN())))
	binary.LittleEndian.PutUint32(params[12:], math.Float32bits(1))
	buf := f.buffer(params)

	run := func(safeMath bool) []float64 {
		lib := f.library(mathMSL, safeMath)
		pso := f.pipeline(&mtlRenderPipelineDescriptor{
			vertexFunction:   f.function(lib, "math_vs"),
			fragmentFunction: f.function(lib, "math_fs"),
			colorAttachment:  opaque(mtlPixelFormatRGBA16Float),
		})
		f.render(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setFragmentBuffer(buf, 0, 0)
			enc.drawPrimitives(mtlPrimitiveTypeTriangle, 0, 6, 1, 0)
		})
		return halves(f.read(target, 0, 0, 2, 2, 8, mtlBlitOptionNone))
	}

	safe := run(true)
	for i := 0; i < len(safe); i += 4 {
		product, equal, differ, inf := safe[i], safe[i+1], safe[i+2], safe[i+3]
		if !math.IsNaN(product) {
			t.Errorf("texel %d: 0 * infinity = %v, want NaN", i/4, product)
		}
		if equal != 0 {
			t.Errorf("texel %d: NaN == NaN is %v, want 0", i/4, equal)
		}
		if differ != 1 {
			t.Errorf("texel %d: NaN != NaN is %v, want 1", i/4, differ)
		}
		if !math.IsInf(inf, 1) {
			t.Errorf("texel %d: infinity * 1 = %v, want +Inf", i/4, inf)
		}
	}
	// The same text with the fast math that is the default of the compiler, for the record.
	t.Logf("safe math: %v", safe[:4])
	t.Logf("fast math: %v", run(false)[:4])
}

// TestDepthSwizzleView checks that a shader reads a view of a depth and stencil texture with the swizzle
// (red, zero, zero, one) as (D, 0, 0, 1).
func TestDepthSwizzleView(t *testing.T) {
	f := newFixture(t)
	const w, h = 4, 4
	ds := f.texture(w, h, mtlPixelFormatDepth32Float_Stencil8, mtlStorageModePrivate, mtlTextureUsageRenderTarget|mtlTextureUsageShaderRead)
	f.render(&mtlRenderPassDescriptor{
		depth:        mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearDepth:   0.25,
		stencil:      mtlRenderPassAttachment{texture: ds, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		clearStencil: 0x5A,
	}, nil)
	view := ds.newTextureViewWithSwizzle(mtlPixelFormatDepth32Float_Stencil8, mtlTextureSwizzleChannels{
		red: mtlTextureSwizzleRed, green: mtlTextureSwizzleZero, blue: mtlTextureSwizzleZero, alpha: mtlTextureSwizzleOne,
	})
	if view.id == 0 {
		t.Fatal("newTextureViewWithSwizzle returned nil")
	}
	defer view.release()
	if view.width() != w || view.height() != h || view.pixelFormat() != mtlPixelFormatDepth32Float_Stencil8 {
		t.Errorf("the view is %d by %d of format %d", view.width(), view.height(), view.pixelFormat())
	}

	target := f.texture(w, h, mtlPixelFormatRGBA16Float, mtlStorageModePrivate, mtlTextureUsageRenderTarget)
	pso := f.quadPipeline("sample_fs", opaque(mtlPixelFormatRGBA16Float), false)
	nearest := f.sampler(&mtlSamplerDescriptor{})
	sample := func(tex mtlTexture) []float64 {
		f.render(&mtlRenderPassDescriptor{
			color:      mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
			clearColor: mtlClearColor{red: 0.5, green: 0.5, blue: 0.5, alpha: 0.5},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setFragmentTexture(tex, 0)
			enc.setFragmentSamplerState(nearest, 0)
			enc.setVertexBuffer(f.buffer(quadParams([4]float32{}, 0)), 0, 0)
			enc.drawPrimitives(mtlPrimitiveTypeTriangle, 0, 6, 1, 0)
		})
		return halves(f.read(target, 0, 0, w, h, 8, mtlBlitOptionNone))
	}

	got := sample(view)
	for i := 0; i < len(got); i += 4 {
		if got[i] != 0.25 || got[i+1] != 0 || got[i+2] != 0 || got[i+3] != 1 {
			t.Errorf("texel %d of the view reads %v, want [0.25 0 0 1]", i/4, got[i:i+4])
		}
	}
	// What the texture itself reads without the view, for the record.
	t.Logf("the view reads %v, the texture reads %v", got[:4], sample(ds)[:4])
}

// The target of TestDynamicStride: a vertex is a point in the column of its position, and an instance is
// a row.
const strideW, strideH = 8, 4

// strideMSL reads three vertex buffers. The red and the green of a texel come from the element of the
// vertex in buffer 1, the blue from the element of the instance in buffer 2, and the alpha from the two
// 16-bit integers of the vertex in buffer 0.
var strideMSL = fmt.Sprintf(`
#include <metal_stdlib>
using namespace metal;

struct StrideIn {
    float2 pos  [[attribute(0)]];
    uint2  ids  [[attribute(1)]];
    float4 vcol [[attribute(2)]];
    float4 icol [[attribute(3)]];
};

struct StrideOut {
    float4 position [[position]];
    float4 color [[user(color)]];
    float size [[point_size]];
};

struct StrideFragment {
    float4 position [[position]];
    float4 color [[user(color)]];
};

vertex StrideOut stride_vs(StrideIn in [[stage_in]], uint iid [[instance_id]]) {
    StrideOut o;
    float x = (in.pos.x + 0.5) / %d.0 * 2.0 - 1.0;
    float y = 1.0 - (float(iid) + 0.5) / %d.0 * 2.0;
    o.position = float4(x, y, 0.0, 1.0);
    o.color = float4(in.vcol.r, in.vcol.g, in.icol.b, float(in.ids.x * 16 + in.ids.y) / 255.0);
    o.size = 1.0;
    return o;
}

fragment float4 stride_fs(StrideFragment in [[stage_in]]) {
    return in.color;
}
`, strideW, strideH)

// TestDynamicStride draws with one pipeline state whose vertex buffer layouts have
// mtlBufferLayoutStrideDynamic. The strides 0, 4, and 16 come from setVertexBufferWithStride, for a
// buffer that steps each vertex and for one that steps every two instances. The draws have indexes of 16
// and of 32 bits, a base vertex, and a vertex start.
func TestDynamicStride(t *testing.T) {
	f := newFixture(t)
	if !f.dev.supportsDynamicStride() {
		t.Fatal("the device has no dynamic stride")
	}
	const divisor = 2

	// Buffer 0: the column and two 16-bit integers of vertex k, 16 bytes each.
	const vertices = 16
	positions := make([]byte, vertices*16)
	for k := range vertices {
		binary.LittleEndian.PutUint32(positions[16*k:], math.Float32bits(float32(k)))
		binary.LittleEndian.PutUint16(positions[16*k+8:], uint16(k))
		binary.LittleEndian.PutUint16(positions[16*k+10:], uint16(15-k))
	}
	// Buffers 1 and 2: 64 elements of four bytes. Element j of buffer 1 has the red 1+j and the green
	// 100+j, and element j of buffer 2 has the blue 10+3j.
	const words = 64
	vertexColors, instanceColors := make([]byte, words*4), make([]byte, words*4)
	for j := range words {
		copy(vertexColors[4*j:], []byte{byte(1 + j), byte(100 + j), 0xEE, 0xEE})
		copy(instanceColors[4*j:], []byte{0xEE, 0xEE, byte(10 + 3*j), 0xEE})
	}
	positionBuf, vertexBuf, instanceBuf := f.buffer(positions), f.buffer(vertexColors), f.buffer(instanceColors)

	index16 := make([]byte, 8*2)
	for i, v := range []uint16{0, 1, 2, 3, 3, 1, 0, 2} {
		binary.LittleEndian.PutUint16(index16[2*i:], v)
	}
	index32 := make([]byte, 6*4)
	for i, v := range []uint32{9, 5, 0, 2, 7, 3} {
		binary.LittleEndian.PutUint32(index32[4*i:], v)
	}
	index16Buf, index32Buf := f.buffer(index16), f.buffer(index32)

	lib := f.library(strideMSL, true)
	pso := f.pipeline(&mtlRenderPipelineDescriptor{
		vertexFunction:   f.function(lib, "stride_vs"),
		fragmentFunction: f.function(lib, "stride_fs"),
		attributes: []mtlVertexAttribute{
			{index: 0, format: mtlVertexFormatFloat2, offset: 0, bufferIndex: 0},
			{index: 1, format: mtlVertexFormatUShort2, offset: 8, bufferIndex: 0},
			{index: 2, format: mtlVertexFormatUChar4Normalized, offset: 0, bufferIndex: 1},
			{index: 3, format: mtlVertexFormatUChar4Normalized, offset: 0, bufferIndex: 2},
		},
		layouts: []mtlVertexBufferLayout{
			{bufferIndex: 0, stride: mtlBufferLayoutStrideDynamic, stepFunction: mtlVertexStepFunctionPerVertex, stepRate: 1},
			{bufferIndex: 1, stride: mtlBufferLayoutStrideDynamic, stepFunction: mtlVertexStepFunctionPerVertex, stepRate: 1},
			{bufferIndex: 2, stride: mtlBufferLayoutStrideDynamic, stepFunction: mtlVertexStepFunctionPerInstance, stepRate: divisor},
		},
		colorAttachment: opaque(mtlPixelFormatRGBA8Unorm),
	})
	target := f.texture(strideW, strideH, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget)

	type draw struct {
		name                         string
		vertexStride, instanceStride int
		vertexOffset, instanceOffset int   // byte offsets of buffers 1 and 2
		instances                    int   // rows that the draw fills
		vertices                     []int // the vertex numbers that the draw reads
		encode                       func(enc mtlRenderCommandEncoder)
	}
	draws := []draw{
		{
			name: "stride 4, indexes of 16 bits", vertexStride: 4, instanceStride: 4, instances: 4,
			vertices: []int{0, 1, 2, 3},
			encode: func(enc mtlRenderCommandEncoder) {
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 4, mtlIndexTypeUInt16, index16Buf, 0, 4, 0, 0)
			},
		},
		{
			name: "stride 16, base vertex 2", vertexStride: 16, instanceStride: 16, instances: 3,
			vertices: []int{2, 3, 4, 5},
			encode: func(enc mtlRenderCommandEncoder) {
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 4, mtlIndexTypeUInt16, index16Buf, 0, 3, 2, 0)
			},
		},
		{
			name: "stride 0 of the vertices and of the instances", vertexStride: 0, instanceStride: 0, instances: 4,
			vertices: []int{4, 2, 1, 3},
			encode: func(enc mtlRenderCommandEncoder) {
				// The indexes 3, 1, 0, 2 from byte 8 of the index buffer.
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 4, mtlIndexTypeUInt16, index16Buf, 8, 4, 1, 0)
			},
		},
		{
			name: "stride 0 with offsets", vertexStride: 0, instanceStride: 0, vertexOffset: 20, instanceOffset: 36, instances: 2,
			vertices: []int{0, 1, 2, 3},
			encode: func(enc mtlRenderCommandEncoder) {
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 4, mtlIndexTypeUInt16, index16Buf, 0, 2, 0, 0)
			},
		},
		{
			name: "indexes of 32 bits, base vertex 1, offsets", vertexStride: 16, instanceStride: 4, vertexOffset: 8, instanceOffset: 12, instances: 4,
			vertices: []int{6, 1, 3},
			encode: func(enc mtlRenderCommandEncoder) {
				// The indexes 5, 0, 2 from byte 4 of the index buffer.
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 3, mtlIndexTypeUInt32, index32Buf, 4, 4, 1, 0)
			},
		},
		{
			name: "negative base vertex", vertexStride: 4, instanceStride: 16, instances: 1,
			vertices: []int{0, 5, 1},
			encode: func(enc mtlRenderCommandEncoder) {
				// The indexes 2, 7, 3 from byte 12 of the index buffer.
				enc.drawIndexedPrimitives(mtlPrimitiveTypePoint, 3, mtlIndexTypeUInt32, index32Buf, 12, 1, -2, 0)
			},
		},
		{
			name: "no indexes, vertex start 3", vertexStride: 4, instanceStride: 16, instances: 3,
			vertices: []int{3, 4, 5, 6},
			encode: func(enc mtlRenderCommandEncoder) {
				enc.drawPrimitives(mtlPrimitiveTypePoint, 3, 4, 3, 0)
			},
		},
	}
	for _, d := range draws {
		f.render(&mtlRenderPassDescriptor{
			color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
		}, func(enc mtlRenderCommandEncoder) {
			enc.setRenderPipelineState(pso)
			enc.setVertexBufferWithStride(positionBuf, 0, 16, 0)
			enc.setVertexBufferWithStride(vertexBuf, d.vertexOffset, d.vertexStride, 1)
			enc.setVertexBufferWithStride(instanceBuf, d.instanceOffset, d.instanceStride, 2)
			d.encode(enc)
		})
		want := make([]byte, strideW*strideH*4)
		for row := range d.instances {
			for _, v := range d.vertices {
				vertexWord := d.vertexOffset/4 + d.vertexStride/4*v
				instanceWord := d.instanceOffset/4 + d.instanceStride/4*(row/divisor)
				copy(want[(row*strideW+v)*4:], []byte{
					byte(1 + vertexWord), byte(100 + vertexWord), byte(10 + 3*instanceWord), byte(16*v + 15 - v),
				})
			}
		}
		if got := f.read(target, 0, 0, strideW, strideH, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
			t.Errorf("%s: got%s\nwant%s", d.name, dump(got, strideW), dump(want, strideW))
		}
	}

	// One encoder that changes only the offset and the stride between two draws.
	f.render(&mtlRenderPassDescriptor{
		color: mtlRenderPassAttachment{texture: target, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
	}, func(enc mtlRenderCommandEncoder) {
		enc.setRenderPipelineState(pso)
		enc.setVertexBufferWithStride(positionBuf, 0, 16, 0)
		enc.setVertexBufferWithStride(vertexBuf, 0, 4, 1)
		enc.setVertexBufferWithStride(instanceBuf, 0, 4, 2)
		enc.setScissorRect(mtlScissorRect{x: 0, y: 0, width: 2, height: 1})
		enc.drawPrimitives(mtlPrimitiveTypePoint, 0, 4, 1, 0)
		enc.setVertexBufferOffsetWithStride(8, 16, 1)
		enc.setScissorRect(mtlScissorRect{x: 2, y: 0, width: 2, height: 1})
		enc.drawPrimitives(mtlPrimitiveTypePoint, 0, 4, 1, 0)
	})
	want := make([]byte, strideW*strideH*4)
	for v := range 4 {
		word := v
		if v >= 2 {
			word = 2 + 4*v
		}
		copy(want[v*4:], []byte{byte(1 + word), byte(100 + word), 10, byte(16*v + 15 - v)})
	}
	if got := f.read(target, 0, 0, strideW, strideH, 4, mtlBlitOptionNone); !bytes.Equal(got, want) {
		t.Errorf("setVertexBufferOffsetWithStride: got%s\nwant%s", dump(got, strideW), dump(want, strideW))
	}
}

// deallocProbe tells whether Metal freed the objects that it watches. It ties a new NSObject to each
// watched object, so the NSObject lives exactly as long as the object, and keeps a weak reference to the
// NSObject, which the Objective-C runtime clears when the NSObject dies. The weak references are in C
// memory, because the runtime writes them from its own threads.
type deallocProbe struct {
	t                   *testing.T
	slots               uintptr
	n, capacity         int
	setAssociatedObject uintptr
	initWeak            uintptr
	loadWeakRetained    uintptr
	destroyWeak         uintptr
	classNSObject       objc.Class
}

func newDeallocProbe(t *testing.T, capacity int) *deallocProbe {
	t.Helper()
	sym := func(name string) uintptr {
		p, err := purego.Dlsym(purego.RTLD_DEFAULT, name)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := &deallocProbe{
		t:                   t,
		capacity:            capacity,
		setAssociatedObject: sym("objc_setAssociatedObject"),
		initWeak:            sym("objc_initWeak"),
		loadWeakRetained:    sym("objc_loadWeakRetained"),
		destroyWeak:         sym("objc_destroyWeak"),
		classNSObject:       objc.GetClass("NSObject"),
	}
	p.slots, _, _ = purego.SyscallN(sym("calloc"), uintptr(capacity), unsafe.Sizeof(uintptr(0)))
	if p.slots == 0 {
		t.Fatal("calloc failed")
	}
	free := sym("free")
	t.Cleanup(func() {
		for i := range p.n {
			purego.SyscallN(p.destroyWeak, p.slots+uintptr(i)*unsafe.Sizeof(uintptr(0)))
		}
		purego.SyscallN(free, p.slots)
	})
	return p
}

// watch starts to watch the object id.
func (p *deallocProbe) watch(id objc.ID) {
	if p.n == p.capacity {
		p.t.Fatal("the probe is full")
	}
	slot := p.slots + uintptr(p.n)*unsafe.Sizeof(uintptr(0))
	p.n++
	sentinel := objc.ID(msgSend(objc.ID(p.classNSObject), selNew))
	const associationRetainNonatomic = 1
	// The address of the slot is the key, which is different for every watched object.
	purego.SyscallN(p.setAssociatedObject, uintptr(id), slot, uintptr(sentinel), associationRetainNonatomic)
	purego.SyscallN(p.initWeak, slot, uintptr(sentinel))
	release(sentinel)
}

// alive returns how many watched objects still exist.
func (p *deallocProbe) alive() int {
	alive := 0
	for i := range p.n {
		o, _, _ := purego.SyscallN(p.loadWeakRetained, p.slots+uintptr(i)*unsafe.Sizeof(uintptr(0)))
		if o != 0 {
			alive++
			release(objc.ID(o))
		}
	}
	return alive
}

// physFootprint returns the memory that the process takes, as the system counts it.
func physFootprint(t *testing.T) uint64 {
	t.Helper()
	fn, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pid_rusage")
	if err != nil {
		t.Fatal(err)
	}
	// struct rusage_info_v0: a UUID of 16 bytes, then 64-bit counters. The footprint is the eighth.
	var info [16]uint64
	if r, _, _ := purego.SyscallN(fn, uintptr(os.Getpid()), 0, uintptr(unsafe.Pointer(&info))); int32(r) != 0 {
		t.Fatalf("proc_pid_rusage returned %d", int32(r))
	}
	return info[9]
}

// TestLifetime makes and releases the objects of one frame 1,000 times, each time in an autorelease pool,
// and checks that Metal freed every one of them and that the memory of the device and of the process did
// not grow with them.
func TestLifetime(t *testing.T) {
	f := newFixture(t)
	const (
		iterations = 1000
		side       = 256
		bytesEach  = side * side * 4 // of the texture, and of the buffer
	)
	pso := f.quadPipeline("color_fs", opaque(mtlPixelFormatRGBA8Unorm), false)
	params := f.buffer(quadParams([4]float32{0.2, 0.4, 0.6, 0.8}, 0))
	probe := newDeallocProbe(t, iterations*6)

	frame := func(i int, watch, wait bool) {
		withAutoreleasePool(func() {
			tex := f.dev.newTexture(side, side, mtlPixelFormatRGBA8Unorm, mtlStorageModePrivate, mtlTextureUsageRenderTarget|mtlTextureUsageShaderRead)
			view := tex.newTextureViewWithSwizzle(mtlPixelFormatRGBA8Unorm, mtlTextureSwizzleChannels{
				red: mtlTextureSwizzleBlue, green: mtlTextureSwizzleGreen, blue: mtlTextureSwizzleRed, alpha: mtlTextureSwizzleAlpha,
			})
			buf := f.dev.newBufferWithLength(bytesEach, mtlResourceStorageModeShared)
			cb := f.queue.commandBuffer()
			if tex.id == 0 || view.id == 0 || buf.id == 0 || cb.id == 0 {
				t.Fatalf("iteration %d: an object is nil", i)
			}
			render := cb.renderCommandEncoder(&mtlRenderPassDescriptor{
				color: mtlRenderPassAttachment{texture: tex, loadAction: mtlLoadActionClear, storeAction: mtlStoreActionStore},
			})
			render.setRenderPipelineState(pso)
			render.setViewport(mtlViewport{width: side, height: side, zfar: 1})
			drawQuad(render, params)
			render.endEncoding()
			blit := cb.blitCommandEncoder()
			blit.copyFromTextureToBuffer(tex, mtlOrigin{}, mtlSize{width: side, height: side, depth: 1}, buf, 0, side*4, bytesEach)
			blit.endEncoding()
			if watch {
				for _, id := range []objc.ID{tex.id, view.id, buf.id, cb.id, render.id, blit.id} {
					probe.watch(id)
				}
			}
			render.release()
			blit.release()
			cb.commit()
			if wait {
				cb.waitUntilCompleted()
				if s := cb.status(); s != mtlCommandBufferStatusCompleted {
					t.Fatalf("iteration %d: status %d: %v", i, s, cb.err())
				}
				b := buf.bytes()
				if first, last := b[:4], b[len(b)-4:]; !bytes.Equal(first, []byte{51, 102, 153, 204}) || !bytes.Equal(last, first) {
					t.Fatalf("iteration %d: the GPU wrote % d ... % d", i, first, last)
				}
			}
			// The command buffer keeps what it uses alive until the GPU ran it, so the caller can let
			// everything go right after the commit.
			cb.release()
			buf.release()
			view.release()
			tex.release()
		})
	}

	// The first frames fill the caches of Metal, which are not a leak.
	for i := range 32 {
		frame(i, false, i%8 == 7)
	}
	allocated, footprint := f.dev.currentAllocatedSize(), physFootprint(t)
	for i := range iterations {
		// A wait every 16 frames bounds what is in flight.
		frame(i, true, i%16 == 15 || i == iterations-1)
	}

	// The GPU ran the last command buffer. Metal frees a command buffer after its completion, on a thread
	// of its own, so the last ones need a moment.
	deadline := time.Now().Add(10 * time.Second)
	alive := probe.alive()
	for alive != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		alive = probe.alive()
	}
	if alive != 0 {
		t.Errorf("%d of %d objects are still alive", alive, probe.n)
	}
	if probe.n != iterations*6 {
		t.Errorf("the probe watched %d objects, want %d", probe.n, iterations*6)
	}

	// A leak of the textures or of the buffers alone would be iterations * bytesEach, 250 MiB. The driver
	// keeps pools for the work in flight, which grow by about 25 MiB while frames follow each other and
	// which it returns when the queue is idle, so the limit leaves room for them.
	const slack = 64 << 20
	allocatedNow, footprintNow := f.dev.currentAllocatedSize(), physFootprint(t)
	t.Logf("device memory %d -> %d bytes, process footprint %d -> %d bytes, %d objects freed",
		allocated, allocatedNow, footprint, footprintNow, probe.n-alive)
	if allocatedNow > allocated+slack {
		t.Errorf("the device memory grew from %d to %d bytes", allocated, allocatedNow)
	}
	if footprintNow > footprint+slack {
		t.Errorf("the process footprint grew from %d to %d bytes", footprint, footprintNow)
	}
}

// TestAutoreleasePool checks that pools nest and that a pool closes when its function panics.
func TestAutoreleasePool(t *testing.T) {
	f := newFixture(t)
	probe := newDeallocProbe(t, 4)
	withAutoreleasePool(func() {
		withAutoreleasePool(func() {
			// Metal returns this command buffer autoreleased, and nothing retains it.
			probe.watch(objc.ID(msgSend(f.queue.id, selCommandBuffer)))
			if probe.alive() != 1 {
				t.Error("the command buffer died inside its pool")
			}
		})
		if probe.alive() != 0 {
			t.Error("the inner pool did not free the command buffer")
		}
		// commandBuffer retains, so the pool of the caller does not own the result.
		cb := f.queue.commandBuffer()
		probe.watch(cb.id)
		defer func() {
			if probe.alive() != 1 {
				t.Error("the retained command buffer died with a pool")
			}
			cb.release()
			if probe.alive() != 0 {
				t.Error("the release did not free the command buffer")
			}
		}()
	})

	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not pass through withAutoreleasePool")
			}
		}()
		withAutoreleasePool(func() {
			probe.watch(objc.ID(msgSend(f.queue.id, selCommandBuffer)))
			panic("test")
		})
	}()
	if probe.alive() != 0 {
		t.Error("the pool of a function that panicked did not free the command buffer")
	}
}

// TestMsgSendAllocates checks that the calls of a draw do not allocate.
func TestMsgSendAllocates(t *testing.T) {
	// The race detector makes a sync.Pool drop some of what it gets, so msgSend allocates a new buffer
	// now and then.
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "-race" && s.Value == "true" {
				t.Skip("a sync.Pool allocates with the race detector")
			}
		}
	}
	f := newFixture(t)
	buf := f.buffer(make([]byte, 64))
	if n := testing.AllocsPerRun(100, func() {
		_ = buf.length()
		_ = buf.contents()
		retain(buf.id)
		release(buf.id)
	}); n != 0 {
		t.Errorf("four messages allocate %v times, want 0", n)
	}
}
