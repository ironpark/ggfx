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

// Package drivertest provides a reusable conformance suite for graphicsdriver.Graphics
// implementations (Go backends, fakedriver, remote, and future native/Zig backends).
package drivertest

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// Options configures a conformance run.
type Options struct {
	// Run executes fn on the driver's render thread within an active Begin/End batch.
	// If nil, RunSuite uses DefaultRunner(g).
	Run func(fn func(graphicsdriver.Graphics) error) error

	// Trim invokes g.Trim on the driver's render thread outside a Begin/End batch.
	// If nil and Run is nil, RunSuite calls g.Trim directly; if nil and Run is set,
	// RunSuite invokes g.Trim inside Run.
	Trim func() error

	// CheckDrawPixels enables pixel readback verification after DrawTriangles.
	// Set to true for real GPU drivers and false for non-rasterizing fakes like fakedriver.
	CheckDrawPixels bool
}

// DefaultRunner returns a runner that invokes Begin, fn, and End(FlushModeEndFrame) directly on g.
func DefaultRunner(g graphicsdriver.Graphics) func(func(graphicsdriver.Graphics) error) error {
	return func(fn func(graphicsdriver.Graphics) error) error {
		if err := g.Begin(); err != nil {
			return err
		}
		err := fn(g)
		return errors.Join(err, g.End(graphicsdriver.FlushModeEndFrame))
	}
}

// allocVersions returns versions for one draw's uniform blocks. They come from
// the process-wide allocator, so the suite can share a live driver with
// graphicscommand without either mistaking the other's blocks for its own.
func allocVersions() graphicsdriver.UniformVersions {
	return graphicsdriver.UniformVersions{
		Internal: graphicsdriver.NewUniformVersion(),
		User:     graphicsdriver.NewUniformVersion(),
	}
}

// RunSuite verifies the core graphicsdriver.Graphics contract on g.
// Callbacks passed to opts.Run may execute on a dedicated render thread, so
// failures inside them are returned as errors rather than calling t.Fatal.
func RunSuite(t *testing.T, g graphicsdriver.Graphics, opts Options) {
	run := opts.Run
	if run == nil {
		run = DefaultRunner(g)
	}
	trim := opts.Trim
	if trim == nil {
		if opts.Run == nil {
			trim = g.Trim
		} else {
			trim = func() error {
				return run(func(g graphicsdriver.Graphics) error {
					return g.Trim()
				})
			}
		}
	}

	t.Run("Capabilities", func(t *testing.T) {
		if err := run(func(g graphicsdriver.Graphics) error {
			var errs []error
			if !g.SupportsPixelFormat(graphicsdriver.PixelFormatRGBA8) {
				errs = append(errs, errors.New("SupportsPixelFormat(RGBA8) = false, want true"))
			}
			maxSize := g.MaxImageSize()
			if maxSize < 256 {
				errs = append(errs, fmt.Errorf("MaxImageSize() = %d, want >= 256", maxSize))
			}
			caps := g.Capabilities()
			if caps.MaxImageSize != maxSize {
				errs = append(errs, fmt.Errorf("Capabilities().MaxImageSize = %d, want %d", caps.MaxImageSize, maxSize))
			}
			if caps.FlipsY != g.FlipsY() {
				errs = append(errs, fmt.Errorf("Capabilities().FlipsY = %v, want %v", caps.FlipsY, g.FlipsY()))
			}
			if caps.ClipSpaceDepthZeroToOne != g.ClipSpaceDepthZeroToOne() {
				errs = append(errs, fmt.Errorf("Capabilities().ClipSpaceDepthZeroToOne = %v, want %v", caps.ClipSpaceDepthZeroToOne, g.ClipSpaceDepthZeroToOne()))
			}
			if caps.NeedsClearingScreen != g.NeedsClearingScreen() {
				errs = append(errs, fmt.Errorf("Capabilities().NeedsClearingScreen = %v, want %v", caps.NeedsClearingScreen, g.NeedsClearingScreen()))
			}
			if a8 := g.SupportsPixelFormat(graphicsdriver.PixelFormatA8); caps.SupportsA8 != a8 {
				errs = append(errs, fmt.Errorf("Capabilities().SupportsA8 = %v, want %v", caps.SupportsA8, a8))
			}
			if caps2 := g.Capabilities(); caps2 != caps {
				errs = append(errs, fmt.Errorf("Capabilities() not immutable: first %+v, second %+v", caps, caps2))
			}
			return errors.Join(errs...)
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("RGBA8WriteReadRoundTrip", func(t *testing.T) {
		if err := run(func(g graphicsdriver.Graphics) error {
			const w, h = 19, 13
			img, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return err
			}
			defer img.Dispose()

			src := make([]byte, 4*w*h)
			for i := range src {
				src[i] = byte((i*17 + 23) & 0xff)
			}
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{
				{Pixels: src, Region: image.Rect(0, 0, w, h)},
			}); err != nil {
				return err
			}

			got := make([]byte, len(src))
			if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
				{Pixels: got, Region: image.Rect(0, 0, w, h)},
			}); err != nil {
				return err
			}
			if !bytes.Equal(got, src) {
				return errors.New("full RGBA8 round-trip mismatch")
			}

			// Sub-region overwrite and readback.
			sub := image.Rect(3, 2, 11, 9)
			patch := make([]byte, 4*sub.Dx()*sub.Dy())
			for i := range patch {
				patch[i] = byte((i*31 + 7) & 0xff)
			}
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{
				{Pixels: patch, Region: sub},
			}); err != nil {
				return err
			}
			gotSub := make([]byte, len(patch))
			if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
				{Pixels: gotSub, Region: sub},
			}); err != nil {
				return err
			}
			if !bytes.Equal(gotSub, patch) {
				return errors.New("sub-region RGBA8 round-trip mismatch")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("A8WriteReadRoundTrip", func(t *testing.T) {
		if err := run(func(g graphicsdriver.Graphics) error {
			if !g.SupportsPixelFormat(graphicsdriver.PixelFormatA8) {
				return nil
			}
			const w, h = 17, 11
			img, err := g.NewImage(w, h, graphicsdriver.PixelFormatA8)
			if err != nil {
				return err
			}
			defer img.Dispose()

			src := make([]byte, w*h)
			for i := range src {
				src[i] = byte((i*13 + 5) & 0xff)
			}
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{
				{Pixels: src, Region: image.Rect(0, 0, w, h)},
			}); err != nil {
				return err
			}
			got := make([]byte, len(src))
			if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
				{Pixels: got, Region: image.Rect(0, 0, w, h)},
			}); err != nil {
				return err
			}
			if !bytes.Equal(got, src) {
				return errors.New("A8 round-trip mismatch")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("DrawTrianglesCopyAndScissor", func(t *testing.T) {
		prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
		if err != nil {
			t.Fatal(err)
		}
		if err := run(func(g graphicsdriver.Graphics) error {
			const w, h = 16, 16
			src, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return err
			}
			defer src.Dispose()
			dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return err
			}
			defer dst.Dispose()

			sh, err := g.NewShader(prog.Descriptor())
			if err != nil {
				return err
			}
			defer sh.Dispose()

			// Fill src with solid red (200, 40, 20, 255) and dst with zeros.
			srcPix := make([]byte, 4*w*h)
			for i := 0; i < len(srcPix); i += 4 {
				srcPix[i], srcPix[i+1], srcPix[i+2], srcPix[i+3] = 200, 40, 20, 255
			}
			dstPix := make([]byte, 4*w*h)
			if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: srcPix, Region: image.Rect(0, 0, w, h)}}); err != nil {
				return err
			}
			if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: dstPix, Region: image.Rect(0, 0, w, h)}}); err != nil {
				return err
			}

			vs := make([]float32, 4*graphics.VertexFloatCount)
			graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
			is := graphics.QuadIndices()
			if err := g.SetVertices(vs, is); err != nil {
				return err
			}

			uniforms := MakeInternalUniforms(prog, w, h, g.FlipsY())
			clip := image.Rect(4, 4, 12, 12)
			var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
			srcs[0] = src
			versions := allocVersions()
			if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: clip, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, versions); err != nil {
				return err
			}
			// Repeat draw with identical uniform versions to verify driver version caching.
			if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: clip, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, versions); err != nil {
				return err
			}

			if !opts.CheckDrawPixels {
				return nil
			}
			got := make([]byte, 4*w*h)
			if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, w, h)}}); err != nil {
				return err
			}
			for y := range h {
				for x := range w {
					off := 4 * (y*w + x)
					inClip := image.Pt(x, y).In(clip)
					var want [4]byte
					if inClip {
						want = [4]byte{200, 40, 20, 255}
					}
					gotPx := [4]byte(got[off : off+4])
					if gotPx != want {
						return fmt.Errorf("pixel (%d,%d) inClip=%v: got %v, want %v", x, y, inClip, gotPx, want)
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Trim", func(t *testing.T) {
		prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
		if err != nil {
			t.Fatal(err)
		}
		const w, h = 16, 16
		full := image.Rect(0, 0, w, h)
		redPix := make([]byte, 4*w*h)
		bluePix := make([]byte, 4*w*h)
		for i := 0; i < len(redPix); i += 4 {
			redPix[i], redPix[i+1], redPix[i+2], redPix[i+3] = 210, 50, 30, 255
			bluePix[i], bluePix[i+1], bluePix[i+2], bluePix[i+3] = 30, 70, 220, 255
		}

		var src, dst graphicsdriver.Image
		var sh graphicsdriver.Shader
		defer func() {
			if src != nil || dst != nil || sh != nil {
				_ = run(func(graphicsdriver.Graphics) error {
					if sh != nil {
						sh.Dispose()
						sh = nil
					}
					if dst != nil {
						dst.Dispose()
						dst = nil
					}
					if src != nil {
						src.Dispose()
						src = nil
					}
					return nil
				})
			}
		}()

		// 1. Draw and verify pixels before Trim.
		if err := run(func(g graphicsdriver.Graphics) error {
			var err error
			if src, err = g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8); err != nil {
				return err
			}
			if dst, err = g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8); err != nil {
				return err
			}
			if sh, err = g.NewShader(prog.Descriptor()); err != nil {
				return err
			}
			if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: redPix, Region: full}}); err != nil {
				return err
			}
			vs := make([]float32, 4*graphics.VertexFloatCount)
			graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
			is := graphics.QuadIndices()
			if err := g.SetVertices(vs, is); err != nil {
				return err
			}
			uniforms := MakeInternalUniforms(prog, w, h, g.FlipsY())
			var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
			srcs[0] = src
			if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: full, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, allocVersions()); err != nil {
				return err
			}
			if !opts.CheckDrawPixels {
				return nil
			}
			got := make([]byte, len(redPix))
			if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: full}}); err != nil {
				return err
			}
			if !bytes.Equal(got, redPix) {
				return errors.New("pre-Trim draw readback mismatch")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// 2. Call Trim twice outside a batch (verifying idempotency and idle safety).
		if err := trim(); err != nil {
			t.Fatalf("first Trim: %v", err)
		}
		if err := trim(); err != nil {
			t.Fatalf("second Trim: %v", err)
		}

		// 3. Verify live image contents survived Trim and subsequent draw + readback succeeds.
		if err := run(func(g graphicsdriver.Graphics) error {
			if opts.CheckDrawPixels {
				got := make([]byte, len(redPix))
				if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: full}}); err != nil {
					return err
				}
				if !bytes.Equal(got, redPix) {
					return errors.New("post-Trim existing image readback mismatch")
				}
			}
			if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: bluePix, Region: full}}); err != nil {
				return err
			}
			vs := make([]float32, 4*graphics.VertexFloatCount)
			graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
			is := graphics.QuadIndices()
			if err := g.SetVertices(vs, is); err != nil {
				return err
			}
			uniforms := MakeInternalUniforms(prog, w, h, g.FlipsY())
			var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
			srcs[0] = src
			if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: full, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, allocVersions()); err != nil {
				return err
			}
			if opts.CheckDrawPixels {
				got := make([]byte, len(bluePix))
				if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: full}}); err != nil {
					return err
				}
				if !bytes.Equal(got, bluePix) {
					return errors.New("post-Trim redraw readback mismatch")
				}
			}
			sh.Dispose()
			sh = nil
			dst.Dispose()
			dst = nil
			src.Dispose()
			src = nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := trim(); err != nil {
			t.Fatalf("post-dispose Trim: %v", err)
		}
	})

	if opts.CheckDrawPixels {
		t.Run("DisposeIdempotency", func(t *testing.T) {
			RunDisposeIdempotency(t, g, opts)
		})
	}
}

// RunDisposeIdempotency verifies that calling Dispose() more than once on Image and Shader
// instances is a safe no-op and does not corrupt or delete subsequently allocated GPU objects
// that may reuse freed driver handles or IDs.
func RunDisposeIdempotency(t *testing.T, g graphicsdriver.Graphics, opts Options) {
	run := opts.Run
	if run == nil {
		run = DefaultRunner(g)
	}
	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := run(func(g graphicsdriver.Graphics) error {
		const w, h = 16, 16
		full := image.Rect(0, 0, w, h)

		// 1. Offscreen RGBA8 Image double Dispose() must not delete a newly allocated Image.
		img1, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			return err
		}
		pix1 := make([]byte, 4*w*h)
		for i := 0; i < len(pix1); i += 4 {
			pix1[i], pix1[i+1], pix1[i+2], pix1[i+3] = 200, 40, 20, 255
		}
		if err := img1.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix1, Region: full}}); err != nil {
			img1.Dispose()
			return err
		}
		// Trigger framebuffer creation on backends that allocate FBOs lazily (e.g. OpenGL).
		scratch := make([]byte, len(pix1))
		if err := img1.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: scratch, Region: full}}); err != nil {
			img1.Dispose()
			return err
		}
		img1.Dispose()

		img2, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			return err
		}
		defer func() {
			img2.Dispose()
			img2.Dispose()
		}()
		pix2 := make([]byte, 4*w*h)
		for i := 0; i < len(pix2); i += 4 {
			pix2[i], pix2[i+1], pix2[i+2], pix2[i+3] = 30, 180, 220, 255
		}
		if err := img2.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix2, Region: full}}); err != nil {
			return err
		}
		// Second Dispose() on img1 must be an idempotent no-op and leave img2 intact.
		img1.Dispose()

		got2 := make([]byte, len(pix2))
		if err := img2.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got2, Region: full}}); err != nil {
			return err
		}
		if !bytes.Equal(got2, pix2) {
			return errors.New("double Image.Dispose() corrupted subsequently allocated Image")
		}

		// 2. Depth Image double Dispose() (when supported by the driver).
		if d1, err := g.NewDepthImage(w, h, graphicsdriver.PixelFormatRGBA8); err == nil {
			if err := d1.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix1, Region: full}}); err != nil {
				d1.Dispose()
				return err
			}
			if err := d1.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: scratch, Region: full}}); err != nil {
				d1.Dispose()
				return err
			}
			d1.Dispose()

			d2, err := g.NewDepthImage(w, h, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return err
			}
			defer func() {
				d2.Dispose()
				d2.Dispose()
			}()
			if err := d2.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix2, Region: full}}); err != nil {
				return err
			}
			d1.Dispose()

			gotD2 := make([]byte, len(pix2))
			if err := d2.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: gotD2, Region: full}}); err != nil {
				return err
			}
			if !bytes.Equal(gotD2, pix2) {
				return errors.New("double depth Image.Dispose() corrupted subsequently allocated depth Image")
			}
		}

		// 3. Shader double Dispose() must not delete a newly allocated Shader or corrupt bound pipeline state.
		src, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			return err
		}
		defer func() {
			src.Dispose()
			src.Dispose()
		}()
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			return err
		}
		defer func() {
			dst.Dispose()
			dst.Dispose()
		}()

		sh1, err := g.NewShader(prog.Descriptor())
		if err != nil {
			return err
		}

		if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix1, Region: full}}); err != nil {
			sh1.Dispose()
			return err
		}
		vs := make([]float32, 4*graphics.VertexFloatCount)
		graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, w, h, 0, 0, w, h, 1, 1, 1, 1)
		is := graphics.QuadIndices()
		if err := g.SetVertices(vs, is); err != nil {
			sh1.Dispose()
			return err
		}
		uniforms := MakeInternalUniforms(prog, w, h, g.FlipsY())
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		srcs[0] = src
		if err := g.DrawTriangles(dst, srcs, sh1, []graphicsdriver.DstRegion{{Region: full, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, allocVersions()); err != nil {
			sh1.Dispose()
			return err
		}
		sh1.Dispose()

		sh2, err := g.NewShader(prog.Descriptor())
		if err != nil {
			return err
		}
		defer func() {
			sh2.Dispose()
			sh2.Dispose()
		}()
		// Second Dispose() on sh1 after sh2 is created must not affect sh2.
		sh1.Dispose()

		greenPix := make([]byte, 4*w*h)
		for i := 0; i < len(greenPix); i += 4 {
			greenPix[i], greenPix[i+1], greenPix[i+2], greenPix[i+3] = 20, 210, 40, 255
		}
		if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: greenPix, Region: full}}); err != nil {
			return err
		}
		if err := g.DrawTriangles(dst, srcs, sh2, []graphicsdriver.DstRegion{{Region: full, IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, allocVersions()); err != nil {
			return err
		}
		if opts.CheckDrawPixels {
			got := make([]byte, len(greenPix))
			if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: full}}); err != nil {
				return err
			}
			if !bytes.Equal(got, greenPix) {
				return errors.New("double Shader.Dispose() corrupted subsequently allocated Shader draw")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// MakeInternalUniforms returns the uniform block for drawing p into a w x h
// destination: the texture sizes and the projection matrix, with the
// program's own uniforms left zero.
func MakeInternalUniforms(p *shader.Program, w, h int, flipsY bool) []uint32 {
	iw, ih := float32(graphics.InternalImageSize(w)), float32(graphics.InternalImageSize(h))
	u := make([]uint32, graphics.PreservedUniformDwordCount+p.UniformDwordCount)
	u[graphics.DstTextureSizeUniformDwordIndex] = math.Float32bits(iw)
	u[graphics.DstTextureSizeUniformDwordIndex+1] = math.Float32bits(ih)
	u[graphics.SourceTextureSizeUniformDwordIndex] = math.Float32bits(iw)
	u[graphics.SourceTextureSizeUniformDwordIndex+1] = math.Float32bits(ih)
	m := u[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16]
	m[0] = math.Float32bits(2 / iw)
	if flipsY {
		m[5] = math.Float32bits(-2 / ih)
		m[13] = math.Float32bits(1)
	} else {
		m[5] = math.Float32bits(2 / ih)
		m[13] = math.Float32bits(-1)
	}
	m[10] = math.Float32bits(1)
	m[12] = math.Float32bits(-1)
	m[15] = math.Float32bits(1)
	return u
}
