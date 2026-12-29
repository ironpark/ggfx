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

package ggfx

import (
	"fmt"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/render"
)

// ImageDraw is one image DrawImages draws.
type ImageDraw struct {
	// Image is the image to draw.
	Image *Image

	// X and Y translate Image before the options' GeoM applies, as GeoM.Translate on an
	// identity matrix concatenated with it would.
	X, Y float64

	// ColorScale scales Image's colors in place of the options' ColorScale.
	ColorScale ColorScale
}

// DrawImages draws each of draws on i, in order, as DrawImage would with options' GeoM after a
// translation by the draw's X and Y, and the draw's ColorScale in place of options'. It is for
// many small images drawn alike, as the glyphs of a text are: images that share an atlas are
// drawn as one, without the cost of a DrawImage each.
//
// Where a draw could not skip mipmaps, or one of the images is an NV12 external image (see
// [YUVMatrix]), each image is drawn with DrawImage.
func (i *Image) DrawImages(draws []ImageDraw, options *DrawImageOptions) {
	i.copyCheck()

	// Pre-validate every draw entry and option up front so a nil/disposed/self/unreadable entry
	// later in the slice cannot panic after earlier entries have already been flushed or drawn
	// (e.g. in the mipmap fallback path).
	dstDisposed := i.isDisposed()
	var hasNV12 bool
	for k, dr := range draws {
		if dr.Image == nil {
			panic(fmt.Sprintf("ggfx: draws[%d].Image to DrawImages must not be nil", k))
		}
		if dr.Image.isDisposed() {
			panic(fmt.Sprintf("ggfx: draws[%d].Image to DrawImages must not be disposed", k))
		}
		if !dstDisposed && dr.Image.image == i.image {
			panic(fmt.Sprintf("ggfx: draws[%d].Image to DrawImages must be different from the receiver", k))
		}
		if !dr.Image.CanBeSource() {
			panic(fmt.Sprintf("ggfx: draws[%d].Image to DrawImages cannot be used as a rendering source", k))
		}
		hasNV12 = hasNV12 || dr.Image.image.IsNV12()
	}
	var filter builtinshader.Filter
	if options != nil {
		filter = checkFilter(options.Filter)
	}
	if i.isDisposed() || len(draws) == 0 {
		return
	}
	dstBounds, dstOrigin := i.geometry()
	if dstBounds.Empty() {
		for _, dr := range draws {
			_, _ = dr.Image.geometry()
		}
		return
	}
	dstRegion := dstBounds.Sub(dstOrigin)
	if options == nil {
		options = &DrawImageOptions{}
	}
	if hasNV12 {
		// An NV12 image is drawn with a shader and uniforms of its own, which the quads drawn as
		// one below cannot have. Every draw was validated above, so that none of these panics
		// after another has drawn.
		i.drawImagesOneByOne(draws, options)
		return
	}

	geoM := options.GeoM
	a, b, c, d, _, _ := geoM.elements32()
	det := a*d - b*c
	if det == 0 {
		return
	}
	checkMipmap := !options.DisableMipmaps && !canSkipMipmap(det, filter)

	i.flushPending()
	i.updateAccessTime()

	s := getDrawScratch()
	defer putDrawScratch(s)

	// The translation by (X, Y) and then by geoM, as GeoM.Concat computes it.
	ga, gb, gc, gd := geoM.a_1+1, geoM.b, geoM.c, geoM.d_1+1
	offsetX, offsetY := float64(-dstOrigin.X), float64(-dstOrigin.Y)
	srcs := s.ensureQuadSources(len(draws))
	regs := s.ensureQuadRegions(len(draws))

	if b == 0 && c == 0 {
		// Axis-aligned fast path: emit compact 48-byte QuadInstance records (no index buffer)
		// for index-free instanced rendering on supporting drivers.
		qs := s.ensureQuadInstances(len(draws))
		for k, dr := range draws {
			img := dr.Image
			img.flushPending()
			img.updateAccessTime()
			tx := float64(ga*dr.X) + geoM.tx + offsetX
			ty := float64(gd*dr.Y) + geoM.ty + offsetY
			// One snapshot of the source's region gives both its corners and its clip.
			sr := img.adjustedBounds()
			sx0, sy0, sx1, sy1 := sr.Min.X, sr.Min.Y, sr.Max.X, sr.Max.Y
			cr, cg, cb, ca := dr.ColorScale.apply(1, 1, 1, 1)
			q := graphics.QuadInstanceFromSrcAndScale(float32(sx0), float32(sy0), float32(sx1), float32(sy1), a, d, float32(tx), float32(ty), cr, cg, cb, ca)
			if checkMipmap && render.QuadInstanceUsesMipmap(q) {
				i.drawImagesOneByOne(draws, options)
				return
			}
			qs[k] = q
			srcs[k] = img.image
			regs[k] = sr
		}
		shader := builtinShader(filter, builtinshader.AddressUnsafe)
		i.image.DrawQuadInstances(srcs, qs, options.Blend.internalBlend(), dstRegion, regs, shader.shader)
		return
	}

	const quad = 4 * graphics.VertexFloatCount
	vs := s.ensureVertices(quad * len(draws))
	for k, dr := range draws {
		img := dr.Image
		img.flushPending()
		img.updateAccessTime()
		// As DrawImage translates by the offset after the GeoM.
		tx := float64(ga*dr.X) + float64(gb*dr.Y) + geoM.tx + offsetX
		ty := float64(gc*dr.X) + float64(gd*dr.Y) + geoM.ty + offsetY
		// One snapshot of the source's region gives both its corners and its clip.
		sr := img.adjustedBounds()
		sx0, sy0, sx1, sy1 := sr.Min.X, sr.Min.Y, sr.Max.X, sr.Max.Y
		cr, cg, cb, ca := dr.ColorScale.apply(1, 1, 1, 1)
		qvs := vs[k*quad : (k+1)*quad]
		graphics.QuadVerticesFromSrcAndMatrix(qvs, float32(sx0), float32(sy0), float32(sx1), float32(sy1), a, b, c, d, float32(tx), float32(ty), cr, cg, cb, ca)
		if checkMipmap && render.QuadUsesMipmap(qvs) {
			i.drawImagesOneByOne(draws, options)
			return
		}
		srcs[k] = img.image
		regs[k] = sr
	}

	shader := builtinShader(filter, builtinshader.AddressUnsafe)
	i.image.DrawQuads(srcs, vs, options.Blend.internalBlend(), dstRegion, regs, shader.shader)
}

// drawImagesOneByOne draws each of draws on i with DrawImage, as DrawImages is defined to: with
// options' GeoM after a translation by the draw's X and Y, and the draw's ColorScale.
func (i *Image) drawImagesOneByOne(draws []ImageDraw, options *DrawImageOptions) {
	// Pre-validate every source's geometry (e.g. stale sub-image after SetOrigin) before drawing
	// any entry so a later panic cannot leave earlier entries queued on i.
	for _, dr := range draws {
		_, _ = dr.Image.geometry()
	}
	op := *options
	for _, dr := range draws {
		op.GeoM.Reset()
		op.GeoM.Translate(dr.X, dr.Y)
		op.GeoM.Concat(options.GeoM)
		op.ColorScale = dr.ColorScale
		i.DrawImage(dr.Image, &op)
	}
}
