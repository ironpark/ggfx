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

package ggfx

import (
	"fmt"
	"image"
	"math"
	"unsafe"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/pool"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
)

func canSkipMipmap(det float32, filter builtinshader.Filter) bool {
	if filter != builtinshader.FilterLinear {
		return true
	}
	return math.Abs(float64(det)) >= 0.999
}

// DrawImageOptions represents options for DrawImage.
type DrawImageOptions struct {
	// GeoM is a geometry matrix to draw.
	// The default (zero) value is identity, which draws the image at (0, 0).
	GeoM GeoM

	// ColorScale is a scale of color, applied to premultiplied-alpha colors.
	// The default (zero) value is identity, which is (1, 1, 1, 1).
	ColorScale ColorScale

	// Blend is a blending way of the source color and the destination color.
	// The default (zero) value is the regular alpha blending.
	Blend Blend

	// Filter is a type of texture filter.
	// The default (zero) value is FilterNearest.
	Filter Filter

	// DisableMipmaps disables mipmaps.
	// When Filter is FilterLinear and GeoM shrinks the image, mipmaps are used by default.
	// Mipmap is useful to render a shrunk image with high quality.
	// However, mipmaps add memory and downsampling cost.
	// When DisableMipmaps is true, mipmap is not used.
	// When Filter is not FilterLinear, DisableMipmaps is ignored.
	//
	// The default (zero) value is false.
	DisableMipmaps bool
}

// negZero is -0, the offset that leaves a position untouched bit for bit (see graphics.ConvertVertices).
var negZero = float32(math.Copysign(0, -1))

// vertexFloats returns vertices as floats laid out as graphics.ConvertVertices expects.
func vertexFloats(vertices []Vertex) []float32 {
	if len(vertices) == 0 {
		return nil
	}
	return unsafe.Slice(&vertices[0].DstX, len(vertices)*graphics.VertexFloatCount)
}

// Vertex must consist of exactly graphics.VertexFloatCount floats for vertexFloats.
var _ [unsafe.Sizeof(Vertex{}) - 4*graphics.VertexFloatCount]struct{}

var _ [4*graphics.VertexFloatCount - unsafe.Sizeof(Vertex{})]struct{}

// DrawImage draws the given image on the image i.
//
// DrawImage accepts the options. For details, see the document of
// DrawImageOptions.
//
// For drawing, the pixels of the argument image at the time of this call is
// adopted. Even if the argument image is mutated after this call, the drawing
// result is never affected.
//
// When the given image img is disposed, DrawImage panics.
// When the image i is disposed and img is not, DrawImage does nothing.
//
// When the given image is as same as i, DrawImage panics.
//
// An NV12 external image (see [YUVMatrix]) is converted to RGB as it is drawn, with its alpha 1.
// It has no mipmaps: a draw that shrinks it reads it as it is, with any filter.
//
// DrawImage works more efficiently as batches
// when the successive calls of DrawImage satisfy the below conditions:
//
//   - All render targets are the same (A in A.DrawImage(B, op))
//   - All Blend values are the same
//   - All Filter values are the same
//
// A whole image and its sub-image are considered to be the same, but some
// environments like browsers might not work efficiently (#2471).
//
// Even when all the above conditions are satisfied, multiple draw commands can
// be used in really rare cases. Images usually share an internal
// automatic texture atlas, but when you consume the atlas, or you create a huge
// image, those images cannot be on the same texture atlas. In this case, draw
// commands are separated.
// Another case is when you use an offscreen as a render source. An offscreen
// doesn't share the texture atlas with high probability.
func (i *Image) DrawImage(img *Image, options *DrawImageOptions) {
	i.copyCheck()

	if img == nil {
		panic("ggfx: the given image to DrawImage must not be nil")
	}
	if img.isDisposed() {
		panic("ggfx: the given image to DrawImage must not be disposed")
	}
	var filter builtinshader.Filter
	if options != nil {
		filter = checkFilter(options.Filter)
	}
	if i.isDisposed() {
		return
	}
	if img.image == i.image {
		panic("ggfx: the given image to DrawImage must be different from the receiver")
	}

	dstBounds, dstOrigin := i.geometry()
	sr := img.adjustedBounds()
	if dstBounds.Empty() {
		return
	}
	dr := dstBounds.Sub(dstOrigin)

	if options == nil {
		options = &DrawImageOptions{}
	}

	geoM := options.GeoM
	if dstOrigin.X != 0 || dstOrigin.Y != 0 {
		geoM.Translate(float64(-dstOrigin.X), float64(-dstOrigin.Y))
	}
	a, b, c, d, tx, ty := geoM.elements32()
	det := a*d - b*c
	if det == 0 {
		return
	}

	i.flushPending()
	img.flushPending()

	i.updateAccessTime()
	img.updateAccessTime()

	blend := options.Blend.internalBlend()

	sx0, sy0, sx1, sy1 := sr.Min.X, sr.Min.Y, sr.Max.X, sr.Max.Y
	cr, cg, cb, ca := options.ColorScale.apply(1, 1, 1, 1)

	if img.image.IsNV12() {
		// An NV12 image is drawn with a shader of its own, and never as a quad.
		var vs [4 * graphics.VertexFloatCount]float32
		graphics.QuadVerticesFromSrcAndMatrix(vs[:], float32(sx0), float32(sy0), float32(sx1), float32(sy1), a, b, c, d, tx, ty, cr, cg, cb, ca)
		i.drawNV12(img.image, vs[:], graphics.QuadIndices(), blend, dr, sr, filter, builtinshader.AddressUnsafe)
		return
	}

	shader := builtinShader(filter, builtinshader.AddressUnsafe)
	skipMipmap := options.DisableMipmaps || canSkipMipmap(det, filter)
	if b == 0 && c == 0 {
		q := graphics.QuadInstanceFromSrcAndScale(float32(sx0), float32(sy0), float32(sx1), float32(sy1), a, d, tx, ty, cr, cg, cb, ca)
		if skipMipmap || !render.QuadInstanceUsesMipmap(q) {
			i.image.DrawQuad(img.image, q, blend, dr, sr, shader.shader)
			return
		}
		var vs [4 * graphics.VertexFloatCount]float32
		qa := [1]graphics.QuadInstance{q}
		graphics.ExpandQuadInstances(vs[:], qa[:])
		is := graphics.QuadIndices()
		srcs := [graphics.ShaderSrcImageCount]*render.Image{img.image}
		i.image.DrawTriangles(srcs, vs[:], is, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader.shader, nil, false)
		return
	}

	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromSrcAndMatrix(vs[:], float32(sx0), float32(sy0), float32(sx1), float32(sy1), a, b, c, d, tx, ty, cr, cg, cb, ca)
	is := graphics.QuadIndices()

	srcs := [graphics.ShaderSrcImageCount]*render.Image{img.image}

	i.image.DrawTriangles(srcs, vs[:], is, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader.shader, nil, skipMipmap)
}

// Vertex represents a vertex passed to DrawTriangles.
type Vertex struct {
	// DstX and DstY represents a point on a destination image.
	DstX float32
	DstY float32

	// SrcX and SrcY represents a point on a source image.
	// Be careful that SrcX/SrcY coordinates are on the image's bounds.
	// This means that an upper-left point of a sub-image might not be (0, 0).
	//
	// Before passing vertices to a shader, SrcX/SrcY are converted to texture coordinates of the first image,
	// which is DrawRectShaderOptions.Image[0] or DrawTrianglesShaderOptions.Images[0].
	// If the image is nil, SrcX/SrcY are not converted and used as-is.
	SrcX float32
	SrcY float32

	// ColorR/ColorG/ColorB/ColorA represents color scaling values.
	// Their interpretation depends on the concrete draw call used:
	// - DrawTriangles: straight-alpha or premultiplied-alpha encoded color multiplier.
	//   The format is determined by ColorScaleMode in DrawTrianglesOptions.
	//   If ColorA is 0, the vertex is fully transparent and color is ignored.
	//   If ColorA is 1, the vertex has the color (ColorR, ColorG, ColorB).
	//   Vertex colors are converted to premultiplied-alpha internally and
	//   interpolated linearly respecting alpha.
	// - DrawTrianglesShader: arbitrary floating point values sent to the shader.
	//   These are interpolated linearly and independently of each other.
	ColorR float32
	ColorG float32
	ColorB float32
	ColorA float32

	// Custom0/Custom1/Custom2/Custom3 represents general-purpose values passed to the shader.
	// In order to use them, Fragment must have an additional vec4 argument.
	//
	// These values are valid only when DrawTrianglesShader is used.
	// In other cases, these values are ignored.
	Custom0 float32
	Custom1 float32
	Custom2 float32
	Custom3 float32
}

var _ [0]byte = [unsafe.Sizeof(Vertex{}) - unsafe.Sizeof(float32(0))*graphics.VertexFloatCount]byte{}

// Address represents a sampler address mode.
type Address int

const (
	// AddressUnsafe means there is no guarantee when the texture coordinates are out of range.
	AddressUnsafe Address = Address(builtinshader.AddressUnsafe)

	// AddressClampToZero means that out-of-range texture coordinates return 0 (transparent).
	AddressClampToZero Address = Address(builtinshader.AddressClampToZero)

	// AddressRepeat means that texture coordinates wrap to the other side of the texture.
	AddressRepeat Address = Address(builtinshader.AddressRepeat)
)

// ColorScaleMode is the mode of color scales in vertices.
type ColorScaleMode int

const (
	// ColorScaleModeStraightAlpha indicates color scales in vertices are
	// straight-alpha encoded color multiplier.
	ColorScaleModeStraightAlpha ColorScaleMode = iota

	// ColorScaleModePremultipliedAlpha indicates color scales in vertices are
	// premultiplied-alpha encoded color multiplier.
	ColorScaleModePremultipliedAlpha
)

// DrawTrianglesOptions represents options for DrawTriangles.
type DrawTrianglesOptions struct {

	// ColorScaleMode is the mode of color scales in vertices.
	// The default (zero) value is ColorScaleModeStraightAlpha.
	ColorScaleMode ColorScaleMode

	// Blend is a blending way of the source color and the destination color.
	// The default (zero) value is the regular alpha blending.
	Blend Blend

	// Filter is a type of texture filter.
	// The default (zero) value is FilterNearest.
	Filter Filter

	// Address is a sampler address mode.
	// The default (zero) value is AddressUnsafe.
	Address Address

	// DisableMipmaps disables mipmaps.
	// When Filter is FilterLinear and the draw shrinks the image, mipmaps are used by default.
	// Mipmap is useful to render a shrunk image with high quality.
	// However, mipmaps add memory and downsampling cost.
	// When DisableMipmaps is true, mipmap is not used.
	// When Filter is not FilterLinear, DisableMipmaps is ignored.
	//
	// The default (zero) value is false.
	DisableMipmaps bool
}

// MaxVertexCount is the maximum number of vertices for DrawTriangles and DrawTrianglesShader.
const MaxVertexCount = graphicscommand.MaxVertexCount

// Index is the type of the vertex indices given to [Image.DrawTriangles] and [Image.DrawTrianglesShader].
type Index interface {
	uint16 | uint32
}

// DrawTriangles draws triangles with the specified vertices and their indices.
//
// The indices are uint16 or uint32 values. uint32 indices are used as they are,
// and uint16 indices are converted to uint32 in a temporary pooled buffer.
// For a nil slice, specify the index type explicitly like DrawTriangles[uint16].
//
// img is used as a source image. img cannot be nil.
// If you want to draw triangles with a solid color, use a small white image
// and adjust the color elements in the vertices. For an actual implementation,
// see the example 'vector'.
//
// Vertex contains color values, which are interpreted as straight-alpha colors by default.
// This depends on the option's ColorScaleMode.
//
// If len(vertices) is more than MaxVertexCount, the exceeding part is ignored.
//
// If len(indices) is not multiple of 3, DrawTriangles panics.
//
// If a value in indices is out of range of vertices, or not less than MaxVertexCount, DrawTriangles panics.
//
// The rule in which DrawTriangles works effectively is same as DrawImage's.
//
// When the given image is disposed, DrawTriangles panics.
//
// When the image i is disposed and the given image is not, DrawTriangles does nothing.
//
// An NV12 external image (see [YUVMatrix]) is converted to RGB as it is drawn, and has no
// mipmaps. It has no alpha: with AddressClampToZero the alpha of a fragment is how much of what
// the filter reads is inside the image, so that its edge fades out as that of an opaque RGBA
// image does.
func (i *Image) DrawTriangles[I Index](vertices []Vertex, indices []I, img *Image, options *DrawTrianglesOptions) {
	i.copyCheck()

	if img == nil {
		panic("ggfx: the given image to DrawTriangles must not be nil")
	}
	if img.isDisposed() {
		panic("ggfx: the given image to DrawTriangles must not be disposed")
	}
	if options != nil {
		_ = checkFilter(options.Filter)
		_ = checkAddress(options.Address)
	}
	if i.isDisposed() {
		return
	}
	if len(indices) == 0 {
		return
	}

	s := getDrawScratch()
	defer putDrawScratch(s)
	i.drawTriangles(s, vertices, indices32(s, indices), img, options)
}

// indices32 returns indices as uint32 values. uint32 indices are returned as they are; uint16
// indices are converted in s's temporary index buffer.
func indices32[I Index](s *drawScratch, indices []I) []uint32 {
	if is, ok := any(indices).([]uint32); ok {
		return is
	}
	s.indices = resizeScratch(s.indices, len(indices))
	is := s.indices
	if is16, ok := any(indices).([]uint16); ok {
		graphics.WidenIndices(is, is16)
		return is
	}
	for j, idx := range indices {
		is[j] = uint32(idx)
	}
	return is
}

// checkIndices panics if an index is out of vertexCount vertices.
func checkIndices(indices []uint32, vertexCount int) {
	if graphics.MaxIndex(indices) < uint32(vertexCount) {
		return
	}
	for i, idx := range indices {
		if idx >= uint32(vertexCount) {
			panic(fmt.Sprintf("ggfx: indices[%d] must be less than len(vertices) (%d) but was %d", i, vertexCount, idx))
		}
	}
}

func (i *Image) drawTriangles(s *drawScratch, vertices []Vertex, indices []uint32, img *Image, options *DrawTrianglesOptions) {
	if len(vertices) > graphicscommand.MaxVertexCount {
		// The last part cannot be specified by indices. Just omit them.
		vertices = vertices[:graphicscommand.MaxVertexCount]
	}
	if len(indices)%3 != 0 {
		panic("ggfx: len(indices) % 3 must be 0")
	}
	checkIndices(indices, len(vertices))
	if img.image == i.image {
		panic("ggfx: the given image to DrawTriangles must be different from the receiver")
	}

	dstBounds, dstOrigin := i.geometry()
	srcBounds, srcOrigin := img.geometry()
	if dstBounds.Empty() {
		return
	}
	dr := dstBounds.Sub(dstOrigin)
	var sr image.Rectangle
	if !srcBounds.Empty() {
		sr = srcBounds.Sub(srcOrigin)
	}

	i.flushPending()
	img.flushPending()

	img.updateAccessTime()
	i.updateAccessTime()

	if options == nil {
		options = &DrawTrianglesOptions{}
	}

	blend := options.Blend.internalBlend()

	address := checkAddress(options.Address)
	filter := checkFilter(options.Filter)

	vs := s.ensureVertices(len(vertices) * graphics.VertexFloatCount)
	dx, dy := -float32(dstOrigin.X), -float32(dstOrigin.Y)
	sx, sy := -float32(srcOrigin.X), -float32(srcOrigin.Y)
	var flags graphics.ConvertVerticesFlags
	if options.ColorScaleMode == ColorScaleModeStraightAlpha {
		flags |= graphics.ConvertVerticesPremultiplyAlpha
	}
	graphics.ConvertVertices(vs, vertexFloats(vertices), dx, dy, sx, sy, flags)

	if img.image.IsNV12() {
		// An NV12 image is drawn with a shader of its own.
		i.drawNV12(img.image, vs, indices, blend, dr, sr, filter, address)
		return
	}

	srcs := [graphics.ShaderSrcImageCount]*render.Image{img.image}

	shader := builtinShader(filter, address)

	skipMipmap := options.DisableMipmaps
	if !skipMipmap {
		skipMipmap = filter != builtinshader.FilterLinear
	}
	i.image.DrawTriangles(srcs, vs, indices, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader.shader, nil, skipMipmap)
}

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

// Vertex3D packs 3D vertex attributes (position, normal, UV, color) into a [Vertex]
// for use with [NewShader3D] and [Image.DrawTrianglesShader].
func Vertex3D(pos [3]float32, normal [3]float32, uv [2]float32, col [4]float32) Vertex {
	return Vertex{
		DstX: pos[0], DstY: pos[1],
		SrcX: uv[0], SrcY: uv[1],
		ColorR: col[0], ColorG: col[1], ColorB: col[2], ColorA: col[3],
		Custom0: pos[2], Custom1: normal[0], Custom2: normal[1], Custom3: normal[2],
	}
}

// DrawTrianglesShaderOptions represents options for DrawTrianglesShader.
type DrawTrianglesShaderOptions struct {

	// Blend is a blending way of the source color and the destination color.
	// The default (zero) value is the regular alpha blending.
	Blend Blend

	// Uniforms is the shader's uniform block, created with [Shader.NewUniforms] and populated
	// via its typed setters. It must belong to the shader of the draw.
	//
	// The default (zero) value is nil, which passes zero values for every declared uniform.
	Uniforms *Uniforms

	// Images is a set of the source images. The images may have different sizes.
	Images [4]*Image

	// DepthTest specifies the depth comparison function.
	// The default (zero) value is DepthNone (depth testing disabled).
	DepthTest DepthFunc

	// DepthWrite specifies whether passing fragments update the destination's depth buffer.
	// The default (zero) value is false (depth writes disabled).
	DepthWrite bool

	// CullMode specifies which triangle faces to cull.
	// The default (zero) value is CullNone (no face culling).
	CullMode CullMode
}

// Check the number of images.
var _ [len(DrawTrianglesShaderOptions{}.Images) - graphics.ShaderSrcImageCount]struct{} = [0]struct{}{}

// DrawTrianglesShader draws triangles with the specified vertices and their indices with the specified shader.
//
// Vertex contains color values, which can be interpreted for any purpose by the shader.
//
// The indices are uint16 or uint32 values, as for [Image.DrawTriangles].
//
// For the details about shaders, see docs/shaders.md.
//
// If one of the specified images is non-nil and is disposed, DrawTrianglesShader panics.
//
// If len(vertices) is more than MaxVertexCount, the exceeding part is ignored.
//
// If len(indices) is not multiple of 3, DrawTrianglesShader panics.
//
// If a value in indices is out of range of vertices, or not less than MaxVertexCount, DrawTrianglesShader panics.
//
// When the given shader is nil or disposed, DrawTrianglesShader panics.
//
// If DepthTest is not DepthNone or DepthWrite is true with a 2D shader (one not created with
// [NewShader3D]), DrawTrianglesShader panics.
//
// When a specified image is non-nil and is disposed, DrawTrianglesShader panics.
//
// When a specified image is an NV12 external image (see [YUVMatrix]), DrawTrianglesShader panics:
// a shader reads its sources as they are, and those of an NV12 image are planes of YCbCr. Draw
// the image to an RGBA image with [Image.DrawImage] first, and give that one.
//
// If Uniforms was not created by the given shader, DrawTrianglesShader panics.
//
// Even if a result is an invalid color as a premultiplied-alpha color, i.e. an alpha value exceeds other color values,
// the value is kept and is not clamped.
//
// When the image i is disposed and no invalid shader, options, or image is given, DrawTrianglesShader does nothing.
func (i *Image) DrawTrianglesShader[I Index](vertices []Vertex, indices []I, shader *Shader, options *DrawTrianglesShaderOptions) {
	i.copyCheck()

	if shader == nil {
		panic("ggfx: the given shader to DrawTrianglesShader must not be nil")
	}
	if shader.isDisposed() {
		panic("ggfx: the given shader to DrawTrianglesShader must not be disposed")
	}

	if options != nil {
		_ = checkDepthFunc(options.DepthTest)
		_ = checkCullMode(options.CullMode)
		if !shader.Is3D() && (options.DepthTest != DepthNone || options.DepthWrite) {
			panic("ggfx: DepthTest and DepthWrite require a 3D shader (NewShader3D)")
		}
		for _, img := range options.Images {
			if img == nil {
				continue
			}
			if img.isDisposed() {
				panic("ggfx: the given image to DrawTrianglesShader must not be disposed")
			}
			panicIfNV12ShaderSource("DrawTrianglesShader", img)
		}
		checkUniforms(shader, options.Uniforms)
	}

	if i.isDisposed() {
		return
	}

	if len(indices) == 0 {
		return
	}

	s := getDrawScratch()
	defer putDrawScratch(s)
	i.drawTrianglesShader(s, vertices, indices32(s, indices), shader, options)
}

func (i *Image) drawTrianglesShader(s *drawScratch, vertices []Vertex, indices []uint32, shader *Shader, options *DrawTrianglesShaderOptions) {
	if options == nil {
		options = &DrawTrianglesShaderOptions{}
	}

	if len(vertices) > graphicscommand.MaxVertexCount {
		// The last part cannot be specified by indices. Just omit them.
		vertices = vertices[:graphicscommand.MaxVertexCount]
	}
	if len(indices)%3 != 0 {
		panic("ggfx: len(indices) % 3 must be 0")
	}
	checkIndices(indices, len(vertices))
	for _, img := range options.Images {
		if img != nil && img.image == i.image {
			panic("ggfx: the given image to DrawTrianglesShader must be different from the receiver")
		}
	}

	dstBounds, dstOrigin := i.geometry()
	if dstBounds.Empty() {
		for _, img := range options.Images {
			if img != nil {
				_, _ = img.geometry()
			}
		}
		return
	}
	dr := dstBounds.Sub(dstOrigin)

	i.flushPending()
	imgs, srcRegions := useShaderSources(&options.Images)
	i.updateAccessTime()

	blend := options.Blend.internalBlend()

	var vs []float32
	if shader.Is3D() {
		vs = vertexFloats(vertices)
	} else {
		vs = s.ensureVertices(len(vertices) * graphics.VertexFloatCount)
		dx, dy := -float32(dstOrigin.X), -float32(dstOrigin.Y)
		sx, sy := negZero, negZero
		if src := options.Images[0]; src != nil {
			sx, sy = src.positionOffsetF32()
		}
		graphics.ConvertVertices(vs, vertexFloats(vertices), dx, dy, sx, sy, graphics.ConvertVerticesCopyCustom)
	}

	renderState := graphicsdriver.RenderState{
		DepthTest:  checkDepthFunc(options.DepthTest),
		DepthWrite: options.DepthWrite,
		CullMode:   checkCullMode(options.CullMode),
	}

	uniforms := uniformsSlice(shader, options.Uniforms)
	i.image.DrawTriangles(imgs, vs, indices, blend, renderState, dr, srcRegions, shader.shader, uniforms, true)
}

// useShaderSources flushes the pending work of the source images of a shader draw and marks them
// used, and returns their images and the regions they are drawn from.
func useShaderSources(images *[graphics.ShaderSrcImageCount]*Image) (imgs [graphics.ShaderSrcImageCount]*render.Image, regions [graphics.ShaderSrcImageCount]image.Rectangle) {
	for k, img := range images {
		if img == nil {
			continue
		}
		img.flushPending()
		img.updateAccessTime()
		imgs[k] = img.image
		regions[k] = img.adjustedBounds()
	}
	return imgs, regions
}

// DrawRectShaderOptions represents options for DrawRectShader.
type DrawRectShaderOptions struct {
	// GeoM is a geometry matrix to draw.
	// The default (zero) value is identity, which draws the rectangle at (0, 0).
	GeoM GeoM

	// ColorScale is a scale of color.
	// This scaling values are passed to the shader as v.color in fragment.
	// The default (zero) value is identity, which is (1, 1, 1, 1).
	ColorScale ColorScale

	// Blend is a blending way of the source color and the destination color.
	// The default (zero) value is the regular alpha blending.
	Blend Blend

	// Uniforms is the shader's uniform block, created with [Shader.NewUniforms] and populated
	// via its typed setters. It must belong to the shader of the draw.
	//
	// The default (zero) value is nil, which passes zero values for every declared uniform.
	Uniforms *Uniforms

	// Images is a set of the source images.
	// All the images' sizes must be the same.
	Images [4]*Image
}

// Check the number of images.
var _ [len(DrawRectShaderOptions{}.Images)]struct{} = [graphics.ShaderSrcImageCount]struct{}{}

// DrawRectShader draws a rectangle with the specified width and height with the specified shader.
//
// For the details about shaders, see docs/shaders.md.
//
// When the given shader is nil or disposed, DrawRectShader panics.
// When the given shader was created with [NewShader3D], DrawRectShader panics.
// When one of the specified image is non-nil and its size is different from (width, height), DrawRectShader panics.
// When one of the specified image is non-nil and is disposed, DrawRectShader panics.
// When one of the specified image is an NV12 external image (see [YUVMatrix]), DrawRectShader
// panics, as [Image.DrawTrianglesShader] does.
//
// If Uniforms was not created by the given shader, DrawRectShader panics.
//
// In a shader, v.src_pos in fragment represents a position in a source image.
// If no source images are specified, v.src_pos represents the position from (0, 0) to (width, height) in pixels,
// and src0_size returns (width, height).
//
// Even if a result is an invalid color as a premultiplied-alpha color, i.e. an alpha value exceeds other color values,
// the value is kept and is not clamped.
//
// When the image i is disposed and no invalid shader, options, or image is given, DrawRectShader does nothing.
func (i *Image) DrawRectShader(width, height int, shader *Shader, options *DrawRectShaderOptions) {
	i.copyCheck()

	if shader == nil {
		panic("ggfx: the given shader to DrawRectShader must not be nil")
	}
	if shader.isDisposed() {
		panic("ggfx: the given shader to DrawRectShader must not be disposed")
	}
	if shader.Is3D() {
		panic("ggfx: DrawRectShader cannot be used with a 3D shader; use DrawTrianglesShader")
	}

	if options != nil {
		for _, img := range options.Images {
			if img == nil {
				continue
			}
			if img.isDisposed() {
				panic("ggfx: the given image to DrawRectShader must not be disposed")
			}
			panicIfNV12ShaderSource("DrawRectShader", img)
		}
		checkUniforms(shader, options.Uniforms)
	}

	if i.isDisposed() {
		return
	}

	if options == nil {
		options = &DrawRectShaderOptions{}
	}

	for _, img := range options.Images {
		if img == nil {
			continue
		}
		if img.image == i.image {
			panic("ggfx: the given image to DrawRectShader must be different from the receiver")
		}
		if img.Bounds().Size() != image.Pt(width, height) {
			panic("ggfx: all the source images must be the same size with the rectangle")
		}
	}

	dstBounds, dstOrigin := i.geometry()
	if dstBounds.Empty() {
		return
	}
	dr := dstBounds.Sub(dstOrigin)

	geoM := options.GeoM
	if dstOrigin.X != 0 || dstOrigin.Y != 0 {
		geoM.Translate(float64(-dstOrigin.X), float64(-dstOrigin.Y))
	}
	a, b, c, d, tx, ty := geoM.elements32()
	if det := a*d - b*c; det == 0 {
		return
	}

	imgs, srcRegions := useShaderSources(&options.Images)
	i.flushPending()
	i.updateAccessTime()

	if options.Images[0] == nil {
		// Give the source size so that users can get the source size via src0_size (#2166).
		srcRegions[0] = image.Rect(0, 0, width, height)
	}

	blend := options.Blend.internalBlend()

	cr, cg, cb, ca := options.ColorScale.elements()
	var vs [4 * graphics.VertexFloatCount]float32

	// Do not use srcRegions[0].Dx() and srcRegions[0].Dy() as these might be empty.
	graphics.QuadVerticesFromSrcAndMatrix(vs[:],
		float32(srcRegions[0].Min.X), float32(srcRegions[0].Min.Y),
		float32(srcRegions[0].Min.X+width), float32(srcRegions[0].Min.Y+height),
		a, b, c, d, tx, ty, cr, cg, cb, ca)
	is := graphics.QuadIndices()

	uniforms := uniformsSlice(shader, options.Uniforms)
	i.image.DrawTriangles(imgs, vs[:], is, blend, graphicsdriver.RenderState{}, dr, srcRegions, shader.shader, uniforms, true)
}

// drawScratch holds the per-call temporary buffers for drawing, pooled across calls so concurrent
// draws on the same *Image or cached sub-image never share mutable scratch state and oversized
// slices from rare large draws shrink once out of the recent window (and are reclaimed by GC when
// idle via sync.Pool).
type drawScratch struct {
	vertices      []float32
	indices       []uint32
	quadInstances []graphics.QuadInstance
	quadSources   []*render.Image
	quadRegions   []image.Rectangle

	verticesUse      recent.Peak
	indicesUse       recent.Peak
	quadInstancesUse recent.Peak
	quadSourcesUse   recent.Peak
	quadRegionsUse   recent.Peak
}

const (
	minPooledScratch  = 4096
	minPooledQuads    = 2048
	maxPooledVertices = 1 << 22 // 4,194,304 floats (16 MiB)
	maxPooledIndices  = 1 << 21 // 2,097,152 uint32s (8 MiB)
	maxPooledQuads    = 1 << 18 // 262,144 quads (~22 MiB across instances, sources, and regions)
)

var theDrawScratchPool = pool.Pool[*drawScratch]{
	New: func() *drawScratch { return new(drawScratch) },
}

func getDrawScratch() *drawScratch {
	return theDrawScratchPool.Get()
}

func putDrawScratch(s *drawScratch) {
	s.vertices = trimScratchRecent(s.vertices, &s.verticesUse, minPooledScratch, maxPooledVertices)
	s.indices = trimScratchRecent(s.indices, &s.indicesUse, minPooledScratch, maxPooledIndices)
	clear(s.quadSources)
	s.quadInstances = trimScratchRecent(s.quadInstances, &s.quadInstancesUse, minPooledQuads, maxPooledQuads)
	s.quadSources = trimScratchRecent(s.quadSources, &s.quadSourcesUse, minPooledQuads, maxPooledQuads)
	s.quadRegions = trimScratchRecent(s.quadRegions, &s.quadRegionsUse, minPooledQuads, maxPooledQuads)
	theDrawScratchPool.Put(s)
}

func trimScratchRecent[T any](s []T, use *recent.Peak, minLimit, hardLimit int) []T {
	if cap(s) > hardLimit {
		return nil
	}
	use.ObserveNow(len(s))
	limit := max(use.Max(), minLimit)
	if cap(s) > recent.ShrinkFactor*limit {
		return nil
	}
	return s[:0]
}

func (s *drawScratch) ensureVertices(n int) []float32 {
	s.vertices = resizeScratch(s.vertices, n)
	return s.vertices
}

func (s *drawScratch) ensureQuadInstances(n int) []graphics.QuadInstance {
	s.quadInstances = resizeScratch(s.quadInstances, n)
	return s.quadInstances
}

func (s *drawScratch) ensureQuadSources(n int) []*render.Image {
	s.quadSources = resizeScratch(s.quadSources, n)
	return s.quadSources
}

func (s *drawScratch) ensureQuadRegions(n int) []image.Rectangle {
	s.quadRegions = resizeScratch(s.quadRegions, n)
	return s.quadRegions
}

// zeroUniformBlock is a read-only zero buffer used when a shader with user uniforms is drawn with
// nil Uniforms. Downstream atlas/commandQueue code always copies the passed slice without mutating it.
var zeroUniformBlock [256]uint32

// uniformsSlice returns the user's uniform block for a draw with shader: u.block when u is given,
// or a zero-filled slice of the shader's UniformDwordCount when u is nil. checkUniforms must have
// accepted u.
func uniformsSlice(shader *Shader, u *Uniforms) []uint32 {
	if u != nil {
		return u.block
	}
	n := shader.shader.Program().UniformDwordCount
	if n == 0 {
		return nil
	}
	if n <= len(zeroUniformBlock) {
		return zeroUniformBlock[:n:n]
	}
	return make([]uint32, n)
}

// checkUniforms panics if u cannot be drawn with shader.
func checkUniforms(shader *Shader, u *Uniforms) {
	if u == nil {
		return
	}
	if u.shader != shader {
		panic("ggfx: Uniforms must be created by the shader it is drawn with")
	}
}

func checkFilter(f Filter) builtinshader.Filter {
	if f < 0 || int(f) >= builtinshader.FilterCount {
		panic(fmt.Sprintf("ggfx: invalid Filter value %d", f))
	}
	return builtinshader.Filter(f)
}

func checkAddress(a Address) builtinshader.Address {
	if a < 0 || int(a) >= builtinshader.AddressCount {
		panic(fmt.Sprintf("ggfx: invalid Address value %d", a))
	}
	return builtinshader.Address(a)
}

func checkDepthFunc(df DepthFunc) graphicsdriver.DepthFunc {
	if df > DepthAlways {
		panic(fmt.Sprintf("ggfx: invalid DepthFunc value %d", df))
	}
	return graphicsdriver.DepthFunc(df)
}

func checkCullMode(cm CullMode) graphicsdriver.CullMode {
	if cm > CullFront {
		panic(fmt.Sprintf("ggfx: invalid CullMode value %d", cm))
	}
	return graphicsdriver.CullMode(cm)
}

// resizeScratch returns a slice of length n backed by s's array when it is big enough.
// Otherwise it allocates a new slice without copying s's contents,
// so it is only for buffers whose contents need not be preserved.
func resizeScratch[T any](s []T, n int) []T {
	if cap(s) >= n {
		return s[:n]
	}
	return make([]T, n)
}
