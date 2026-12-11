// Copyright 2018 The Ebiten Authors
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

package graphicsdriver

import (
	"fmt"
	"image"
	"sync/atomic"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
)

type DstRegion struct {
	Region     image.Rectangle
	IndexCount int
}

// QuadDstRegion is a clip region and the number of quad instances drawn within it.
type QuadDstRegion struct {
	Region    image.Rectangle
	QuadCount int
}

// FlushMode specifies whether a command batch completes or presents a frame.
type FlushMode int

const (
	// FlushModeIntermediate submits commands without completing the frame.
	FlushModeIntermediate FlushMode = iota
	// FlushModeEndFrame completes the frame without presenting it.
	FlushModeEndFrame
	// FlushModePresent completes and presents the frame.
	FlushModePresent
)

// DepthFunc specifies the depth comparison function for depth testing.
type DepthFunc uint8

const (
	DepthNone DepthFunc = iota
	DepthLess
	DepthLessEqual
	DepthGreater
	DepthGreaterEqual
	DepthEqual
	DepthAlways
)

// CullMode specifies which triangle faces are culled during rasterization.
type CullMode uint8

const (
	CullNone CullMode = iota
	CullBack
	CullFront
)

// RenderState controls 3D depth-buffer and face-culling state for a draw call.
// The zero value disables depth testing, depth writing, and face culling (2D behavior).
type RenderState struct {
	DepthTest  DepthFunc
	DepthWrite bool
	CullMode   CullMode
}

// DriverCapabilities reports the immutable capabilities of a Graphics driver.
// Capabilities is queried on the render thread after Initialize, and its values must not change
// afterwards. Per-surface Y-flip semantics remain on Surface.FlipsY.
type DriverCapabilities struct {
	MaxImageSize            int
	FlipsY                  bool
	ClipSpaceDepthZeroToOne bool
	NeedsClearingScreen     bool
	SupportsA8              bool
	Supports3D              bool
	SupportsInstancedQuads  bool
}

type Graphics interface {
	Initialize() error
	// Close releases driver-owned GPU resources and must be idempotent. Shutdown is two-phase:
	// first, while the render thread still runs, a driver implementing ContextCloser has
	// CloseContext called on the render thread to release what is bound to its thread-affine API
	// context (see graphicscommand.PrepareCloseDriver); then the render thread is stopped, and
	// Close is called on the caller's (main) thread after every render-thread operation has
	// finished. In SingleThread mode both phases run on the caller's thread. Close must not rely
	// on render-thread affinity.
	Close() error
	// Trim releases idle driver-internal caches (buffer pools, staging/readback buffers, etc.)
	// after waiting for GPU work to complete. Trim is called on the render thread outside a frame.
	Trim() error
	// Capabilities returns the driver's immutable capabilities. Capabilities is called on the render
	// thread after Initialize, and its returned value must not change afterwards.
	Capabilities() DriverCapabilities

	ColorSpace() color.ColorSpace
	Begin() error
	// End ends a command batch with the given flush mode.
	End(mode FlushMode) error
	SetVertices(vertices []float32, indices []uint32) error

	// NewImage creates an offscreen image of the given size and pixel format. A driver is only
	// asked for a format it reports with SupportsPixelFormat.
	NewImage(width, height int, format PixelFormat) (Image, error)

	// NewDepthImage creates an offscreen image of the given size and color pixel format with an
	// attached 32-bit float depth buffer.
	NewDepthImage(width, height int, format PixelFormat) (Image, error)

	// SupportsPixelFormat reports whether NewImage can make images of format, with the semantics
	// PixelFormat documents. Every driver supports PixelFormatRGBA8. SupportsPixelFormat is called
	// after Initialize, on the render thread, and its answer must not change afterwards.
	SupportsPixelFormat(format PixelFormat) bool

	// NewSurface creates a presentation target for the native window described by desc.
	// desc.Transparent asks for a surface that composites with what is behind the window; a driver
	// that cannot present one returns an error. NewSurface is called on the main thread.
	NewSurface(desc SurfaceDescriptor) (Surface, error)
	NeedsClearingScreen() bool
	MaxImageSize() int

	NewShader(desc *ShaderDescriptor) (Shader, error)

	// FlipsY reports whether a draw to an offscreen image takes the projection with Y flipped (see
	// Surface.FlipsY for a screen image). The projection in the uniforms maps the destination's
	// pixels to clip space, its top row to Y = -1; flipped, to Y = 1, as a render target whose rows
	// go down from clip-space Y = 1 needs. The caller writes the projection a draw needs, so that
	// the driver uploads it as given. FlipsY is called after Initialize, and its answer must not
	// change.
	FlipsY() bool

	// ClipSpaceDepthZeroToOne reports whether the driver's normalized device coordinate depth
	// range is [0, 1] (Metal, Direct3D, Vulkan) rather than [-1, 1] (OpenGL / WebGL).
	ClipSpaceDepthZeroToOne() bool

	// DrawTriangles draws srcs onto dst with the given parameters. dst, srcs and shader are the
	// driver's own, made by this Graphics or its surfaces; a nil source is an unused slot.
	// versions identify the contents of uniforms' two blocks.
	DrawTriangles(dst Image, srcs [graphics.ShaderSrcImageCount]Image, shader Shader, dstRegions []DstRegion, indexOffset int, blend Blend, renderState RenderState, uniforms []uint32, versions UniformVersions) error
}

// UniformVersions are the versions of a draw's internal and user uniform blocks. Two blocks of
// one kind with the same version have the same contents, as the driver is given them, so a driver
// that keeps the version of what it last uploaded need not compare the contents. A version is
// never 0, which a driver can keep for none, and is never reused in the process.
type UniformVersions struct {
	Internal uint64
	User     uint64
}

// lastUniformVersion is the last version NewUniformVersion returned.
var lastUniformVersion atomic.Uint64

// NewUniformVersion returns a version no uniform block in the process has had. Whatever makes
// UniformVersions for a driver takes them from here, so that two of them drawing with one driver
// cannot give different contents the same version. The versions count up from 1.
func NewUniformVersion() uint64 {
	return lastUniformVersion.Add(1)
}

// Surface is one presentation target: a window's swap chain or layer, or the default framebuffer
// of a GL context. End(FlushModePresent) presents every surface whose screen image was drawn to
// since the previous flush.
type Surface interface {
	// NewScreenImage returns the image that is presented on this surface. Calling it again
	// replaces the previous screen image. NewScreenImage is called on the render thread.
	NewScreenImage(width, height int) (Image, error)
	// FlipsY reports whether a draw to this surface's screen images takes the projection with Y
	// flipped, as Graphics.FlipsY does for offscreen images. It may be called on any goroutine,
	// and its answer must not change.
	FlipsY() bool
	Dispose()
}

type Resetter interface {
	Reset() error
}

// InstancedQuadDrawer is an optional Graphics interface for index-free instanced rendering of
// axis-aligned quads. Drivers that implement it and advertise Capabilities().SupportsInstancedQuads
// receive compact 48-byte QuadInstance records directly without index buffers.
type InstancedQuadDrawer interface {
	SetQuadInstances(quads []graphics.QuadInstance) error
	DrawQuads(dst Image, srcs [graphics.ShaderSrcImageCount]Image, shader Shader, dstRegions []QuadDstRegion, quadOffset int, blend Blend, uniforms []uint32, versions UniformVersions) error
}

type Image interface {
	Dispose()
	// ReadPixels and WritePixels take pixels in the image's PixelFormat, rows tightly packed:
	// len(Pixels) is BytesPerPixel * Region.Dx() * Region.Dy().
	ReadPixels(args []PixelsArgs) error
	WritePixels(args []PixelsArgs) error
	// ClearDepth clears the image's depth buffer in region to depth. If the image has no depth
	// buffer or region is empty, ClearDepth is a no-op.
	ClearDepth(depth float32, region image.Rectangle) error
}

type PixelsArgs struct {
	Pixels []byte
	Region image.Rectangle
}

// PixelFormat is the format of an image's pixels, on the GPU and in ReadPixels and WritePixels.
//
// A screen image is always PixelFormatRGBA8 as far as the rest of ggfx is concerned, whatever the
// surface's native format is.
type PixelFormat int

const (
	// PixelFormatRGBA8 is four 8-bit unsigned normalized channels of premultiplied-alpha RGBA, 4
	// bytes a pixel in R, G, B, A order. Every driver supports it, and it is the zero value.
	PixelFormatRGBA8 PixelFormat = iota

	// PixelFormatA8 is one 8-bit unsigned normalized channel, 1 byte a pixel. It holds coverage:
	// glyph masks, icon masks, path coverage.
	//
	// A driver that supports it must give it these semantics:
	//
	//   - Sampled in any shader, with any filter, a pixel whose stored value is v reads as
	//     (v, v, v, v): premultiplied white of alpha v. Existing shaders then treat an A8 image
	//     exactly as a white-on-transparent RGBA8 one.
	//   - As a render target, a pixel stores the red channel of the blended result. The blend is
	//     the color (RGB) part of the Blend, with the fragment's alpha available as the source
	//     alpha factor. A destination-alpha blend factor reads 1, as the target has no alpha
	//     channel; blends without one (copy, clear, source-over, lighter, destination-in/out) give
	//     the same red as an RGBA8 target would.
	//   - ReadPixels and WritePixels move 1 byte a pixel.
	//
	// The way to do this is an R8 texture whose sampled swizzle is RRRR:
	//
	//   - Metal: MTLPixelFormatR8Unorm with MTLTextureSwizzleChannels{R, R, R, R} (macOS 10.15, iOS 13).
	//   - OpenGL 3.3+ and OpenGL ES 3.0+: GL_R8 with GL_TEXTURE_SWIZZLE_{R,G,B,A} = GL_RED. GL_R8 is
	//     color-renderable there. WebGL has no texture swizzle: unsupported.
	//   - Direct3D 12: DXGI_FORMAT_R8_UNORM, with the shader resource view's
	//     Shader4ComponentMapping mapping all four components to component 0. The render target
	//     view is a plain R8_UNORM one.
	//   - Direct3D 11 has no component mapping and DXGI_FORMAT_A8_UNORM samples as (0, 0, 0, a):
	//     unsupported.
	//
	// Where a driver does not support it, ggfx makes RGBA8 images in its place and expands the
	// pixels on the CPU (see the atlas package), so a driver never sees PixelFormatA8 it did not
	// report.
	PixelFormatA8
)

// BytesPerPixel returns the size of a pixel of the format in bytes.
func (f PixelFormat) BytesPerPixel() int {
	switch f {
	case PixelFormatRGBA8:
		return 4
	case PixelFormatA8:
		return 1
	}
	panic(fmt.Sprintf("graphicsdriver: unknown pixel format %d", f))
}

// String returns the format's name.
func (f PixelFormat) String() string {
	switch f {
	case PixelFormatRGBA8:
		return "RGBA8"
	case PixelFormatA8:
		return "A8"
	}
	return fmt.Sprintf("PixelFormat(%d)", int(f))
}

type Shader interface {
	Dispose()
}

// CheckSize panics unless width and height are from 1 to maxSize. driver prefixes the message.
func CheckSize(driver string, width, height, maxSize int) {
	if width < 1 {
		panic(fmt.Sprintf("%s: width (%d) must be equal or more than %d", driver, width, 1))
	}
	if height < 1 {
		panic(fmt.Sprintf("%s: height (%d) must be equal or more than %d", driver, height, 1))
	}
	if width > maxSize {
		panic(fmt.Sprintf("%s: width (%d) must be less than or equal to %d", driver, width, maxSize))
	}
	if height > maxSize {
		panic(fmt.Sprintf("%s: height (%d) must be less than or equal to %d", driver, height, maxSize))
	}
}

// VertexAttributeSizes are the float32 counts of a vertex's attributes, in order, which every
// driver lays its vertex buffer out by, attribute i at shader location i: the destination
// position, the source position, the color, then the custom values.
var VertexAttributeSizes = [...]int{2, 2, 4, 4}

// The attributes fill a vertex.
var _ [0]struct{} = [graphics.VertexFloatCount - 12]struct{}{}

// MinVertexBufferBytes is the room a driver's vertex or index buffer may always keep, however
// little recent frames needed.
const MinVertexBufferBytes = 64 << 10
