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

//go:build !playstation5

package opengl

import (
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
)

type Image struct {
	graphics     *Graphics
	texture      textureNative
	depthTexture textureNative
	framebuffer  *framebuffer
	width        int
	height       int

	// format is the format of the texture. A screen image is always PixelFormatRGBA8.
	format graphicsdriver.PixelFormat

	// surface is the surface the image is presented on. It is non-nil iff the image is a screen image.
	surface *Surface

	// screen reports whether the image is the default framebuffer of the context everything is drawn
	// in, which is the screen image of a surface without a Presenter. The other screen images are
	// textures.
	screen bool

	hasDepth          bool
	pendingDepthClear bool
	clearDepthVal     float32

	// lastDrawGen is the Graphics.finishGen of the most recent DrawTriangles referencing this image
	// as destination or source (0 if never drawn or before any draw).
	lastDrawGen uint64
}

// framebuffer is a wrapper of OpenGL's framebuffer.
type framebuffer struct {
	native         framebufferNative
	viewportWidth  int
	viewportHeight int
}

func (i *Image) Dispose() {
	if i.framebuffer != nil {
		i.graphics.context.deleteFramebuffer(i.framebuffer.native)
		i.framebuffer = nil
	}
	if i.depthTexture != 0 {
		i.graphics.context.deleteTexture(i.depthTexture)
		i.depthTexture = 0
	}
	if i.texture != 0 {
		i.graphics.context.deleteTexture(i.texture)
		i.texture = 0
	}
	if i.surface != nil && i.surface.screen == i {
		i.surface.screen = nil
		i.surface.drawn = false
	}
	i.surface = nil
	i.hasDepth = false
	i.pendingDepthClear = false
}

func (i *Image) ClearDepth(depth float32, region image.Rectangle) error {
	if !i.hasDepth {
		return nil
	}
	w, h := i.viewportSize()
	region = region.Intersect(image.Rect(0, 0, w, h))
	if region.Empty() {
		return nil
	}
	if image.Rect(0, 0, i.width, i.height).In(region) {
		i.pendingDepthClear = false
		if err := i.ensureFramebuffer(); err != nil {
			return err
		}
		i.graphics.context.clearDepth(i.framebuffer, depth, image.Rect(0, 0, w, h), false)
		return nil
	}
	// Let any initial full-attachment pendingDepthClear run before the partial clear.
	if err := i.ensureFramebuffer(); err != nil {
		return err
	}
	i.graphics.context.clearDepth(i.framebuffer, depth, region, i.screen)
	return nil
}

func (i *Image) setViewport() error {
	if err := i.ensureFramebuffer(); err != nil {
		return err
	}
	i.graphics.context.setViewport(i.framebuffer)
	return nil
}

func (i *Image) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	if i.surface != nil {
		return errors.New("opengl: ReadPixels cannot be called on the screen")
	}
	if len(args) == 0 {
		return nil
	}
	bpp := i.format.BytesPerPixel()
	hasReads := false
	for _, arg := range args {
		if got, want := len(arg.Pixels), bpp*arg.Region.Dx()*arg.Region.Dy(); got != want {
			return fmt.Errorf("opengl: len(buf) must be %d but was %d at ReadPixels", want, got)
		}
		if !arg.Region.Empty() {
			hasReads = true
		}
	}
	if !hasReads {
		return nil
	}
	if err := i.ensureFramebuffer(); err != nil {
		return err
	}
	i.graphics.context.readFramebufferPixels(i.framebuffer, i.format, args)
	return nil
}

func (i *Image) viewportSize() (int, int) {
	if i.surface != nil {
		// A screen image is projected at its own size, whether it is a texture or the default
		// framebuffer, whose size can't be converted to a power of 2.
		// On browsers, i.width and i.height are used as viewport size and
		// Edge can't treat a bigger viewport than the drawing area (#71).
		return i.width, i.height
	}
	return graphics.InternalImageSize(i.width), graphics.InternalImageSize(i.height)
}

func (i *Image) ensureFramebuffer() error {
	if i.framebuffer != nil {
		return nil
	}

	w, h := i.viewportSize()
	if i.screen {
		i.framebuffer = i.graphics.context.newScreenFramebuffer(w, h)
		return nil
	}

	f, err := i.graphics.context.newFramebuffer(i.texture, i.depthTexture, w, h)
	if err != nil {
		return err
	}
	i.framebuffer = f
	if i.hasDepth && i.pendingDepthClear {
		i.pendingDepthClear = false
		i.graphics.context.clearDepth(i.framebuffer, i.clearDepthVal, image.Rect(0, 0, w, h), false)
	}
	return nil
}

func (i *Image) WritePixels(args []graphicsdriver.PixelsArgs) error {
	if i.surface != nil {
		return errors.New("opengl: WritePixels cannot be called on the screen")
	}
	if len(args) == 0 {
		return nil
	}
	bpp := i.format.BytesPerPixel()
	hasWrites := false
	for _, a := range args {
		if got, want := len(a.Pixels), bpp*a.Region.Dx()*a.Region.Dy(); got != want {
			return fmt.Errorf("opengl: len(pixels) must be %d but %d at WritePixels", want, got)
		}
		if !a.Region.Empty() {
			hasWrites = true
		}
	}
	if !hasWrites {
		return nil
	}

	// Some drivers process glTexSubImage2D without waiting for pending draw commands, even though
	// commands in a single context must be processed in order (#211, #593, #3487).
	// Wait for completion of the pending draw commands explicitly before updating a texture that
	// was referenced by a draw since the last glFinish.
	// The opposite order, draw commands issued after glTexSubImage2D, does not need an explicit wait,
	// as drivers process this ordering correctly.
	if i.lastDrawGen != 0 && i.lastDrawGen == i.graphics.finishGen {
		i.graphics.context.ctx.Finish()
		i.graphics.finishGen++
	}

	ctx := i.graphics.context.ctx
	i.graphics.context.bindTexture(i.texture)
	format := uint32(gl.RGBA)
	if i.format == graphicsdriver.PixelFormatA8 {
		// A row of 1 byte a pixel need not be a multiple of the default alignment of 4.
		format = gl.RED
		ctx.PixelStorei(gl.UNPACK_ALIGNMENT, 1)
		defer ctx.PixelStorei(gl.UNPACK_ALIGNMENT, 4)
	}
	for _, a := range args {
		if a.Region.Empty() {
			continue
		}
		x := int32(a.Region.Min.X)
		y := int32(a.Region.Min.Y)
		width := int32(a.Region.Dx())
		height := int32(a.Region.Dy())
		ctx.TexSubImage2D(gl.TEXTURE_2D, 0, x, y, width, height, format, gl.UNSIGNED_BYTE, a.Pixels)
	}

	return nil
}
