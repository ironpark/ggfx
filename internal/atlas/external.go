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

package atlas

import (
	"errors"
	"fmt"
	"image"
	"runtime"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// Size returns the image's logical size in pixels.
func (i *Image) Size() (int, int) {
	return i.width, i.height
}

// ExternalImportFunc imports an external image, to be released with onRelease, and returns the
// image, or the two planes of an NV12 one with how they are converted to RGB, as
// graphicscommand.NewExternalImage does. uvImg is nil for an image of one plane.
type ExternalImportFunc func(onRelease func()) (yImg, uvImg *graphicscommand.Image, yuvMatrix graphicsdriver.YUVMatrix, yuvRange graphicsdriver.YUVRange, err error)

// NewExternalImage imports an externally backed GPU texture into an isolated, unmanaged,
// non-atlased atlas Image using importFn.
//
// An NV12 image, of two planes, is one Image all the same: the Image owns the chroma plane as it
// owns the Y plane, and they are disposed together when it is deallocated or collected (see
// imageImpl.uvBackend). A draw from it with one of the NV12 shaders takes the chroma plane by
// itself (see NV12Shader).
//
// Even when onRelease is nil, NewExternalImage installs internal release tracking and passes a
// non-nil release wrapper to importFn so that Deallocate and GC cleanup flush disposals and let
// idle applications (via onDeallocate) and PollExternalReleases reclaim OS backing resources
// promptly once GPU reads retire.
//
// onDeallocate (optional) is called when the image is deallocated or collected: someone must poll
// for the release from then on (see PollExternalReleases). It must not block, nor call this package.
func NewExternalImage(
	graphicsDriver graphicsdriver.Graphics,
	importFn ExternalImportFunc,
	onRelease, onDeallocate func(),
) (*Image, error) {
	if !inited.Load() {
		backendsM.Lock()
		err := initialize(graphicsDriver)
		backendsM.Unlock()
		if err != nil {
			return nil, err
		}
	}

	release := &externalRelease{onDeallocate: onDeallocate}
	userRelease := onRelease
	wrappedRelease := func() {
		release.release()
		if userRelease != nil {
			userRelease()
		}
	}

	cmdImg, uvCmdImg, yuvMatrix, yuvRange, err := importFn(wrappedRelease)
	if err != nil {
		return nil, err
	}

	w, h := cmdImg.Size()
	b := &backend{
		width:        w,
		height:       h,
		backendImage: cmdImg,
		format:       graphicsdriver.PixelFormatRGBA8,
	}
	impl := &imageImpl{
		width:     w,
		height:    h,
		imageType: ImageTypeUnmanaged,
		format:    graphicsdriver.PixelFormatRGBA8,
		backend:   b,
		release:   release,
	}
	if uvCmdImg != nil {
		uvW, uvH := uvCmdImg.Size()
		impl.nv12 = true
		impl.uvWidth, impl.uvHeight = uvW, uvH
		impl.yuvMatrix, impl.yuvRange = graphicsdriver.ResolveYUVOptions(yuvMatrix, yuvRange, graphicsdriver.YUVMatrixDefault, graphicsdriver.YUVRangeDefault)
		impl.uvBackend = &backend{
			width:        uvW,
			height:       uvH,
			backendImage: uvCmdImg,
			format:       graphicsdriver.PixelFormatRGBA8,
		}
	}
	i := &Image{imageImpl: impl}

	backendsM.Lock()
	theBackends = append(theBackends, b)
	if impl.uvBackend != nil {
		theBackends = append(theBackends, impl.uvBackend)
	}
	// One cleanup stands for the image, both planes of it.
	i.cleanup = runtime.AddCleanup(i, (*imageImpl).cleanup, i.imageImpl)
	backendsM.Unlock()

	return i, nil
}

// NewExternalIOSurfaceImage imports a macOS IOSurface into an isolated, unmanaged, non-atlased
// atlas Image sized to the surface's authoritative dimensions.
func NewExternalIOSurfaceImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.IOSurfaceDesc, onRelease, onDeallocate func()) (*Image, error) {
	if _, ok := graphicsDriver.(graphicsdriver.IOSurfaceImporter); !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(graphicsDriver, func(wrappedRelease func()) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
		return graphicscommand.NewExternalIOSurfaceImage(graphicsDriver, desc, wrappedRelease)
	}, onRelease, onDeallocate)
}

// NewExternalD3DTextureImage imports a Windows Direct3D shared texture into an isolated,
// unmanaged, non-atlased atlas Image sized to the texture's authoritative dimensions.
func NewExternalD3DTextureImage(graphicsDriver graphicsdriver.Graphics, desc graphicsdriver.D3DSharedTextureDesc, onRelease, onDeallocate func()) (*Image, error) {
	if _, ok := graphicsDriver.(graphicsdriver.D3DTextureImporter); !ok {
		return nil, errors.ErrUnsupported
	}
	return NewExternalImage(graphicsDriver, func(wrappedRelease func()) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
		return graphicscommand.NewExternalD3DTextureImage(graphicsDriver, desc, wrappedRelease)
	}, onRelease, onDeallocate)
}

// IsNV12 reports whether the image is an NV12 external image: one drawn from two planes, with
// one of the NV12 shaders (see NV12Shader), and read with ReadPixelsNV12. It never changes, and
// is safe to call from any goroutine.
func (i *Image) IsNV12() bool {
	return i.nv12
}

// UVSize returns the size of the chroma plane of an NV12 image in texels, and 0, 0 for any other
// image. It never changes, and is safe to call from any goroutine.
func (i *Image) UVSize() (int, int) {
	return i.uvWidth, i.uvHeight
}

// YUVMeta returns the matrix and the range an NV12 image is converted to RGB with, neither of
// them a default, and the defaults for any other image. They never change, and YUVMeta is safe to
// call from any goroutine.
func (i *Image) YUVMeta() (graphicsdriver.YUVMatrix, graphicsdriver.YUVRange) {
	return i.yuvMatrix, i.yuvRange
}

// nv12ChromaRegion returns the texels of a uvW x uvH chroma plane under the luma pixels of
// region, or an empty rectangle for an empty region.
func nv12ChromaRegion(region image.Rectangle, uvW, uvH int) image.Rectangle {
	if region.Empty() {
		return image.Rectangle{}
	}
	// An arithmetic shift floors, for a negative value as well.
	r := image.Rect(region.Min.X>>1, region.Min.Y>>1, (region.Max.X+1)>>1, (region.Max.Y+1)>>1)
	return r.Intersect(image.Rect(0, 0, uvW, uvH))
}

// ReadPixelsNV12 reads region of an NV12 image as premultiplied RGBA8, 4 bytes a pixel, converted
// with uniforms, the uniform block of the NV12 shaders (see graphicsdriver.NV12Uniforms). region
// must be within the image.
//
// The planes of an NV12 image cannot be read as they are, and hold no RGBA either: region is
// drawn, pixel for pixel, to a temporary image, which is read in its place. Like ReadPixels,
// ReadPixelsNV12 works inside a frame and outside one, where it runs what was deferred so far,
// and flushes the commands queued. The caller keeps the image from being deallocated meanwhile.
//
// A deallocated image reads as transparent black.
func (i *Image) ReadPixelsNV12(graphicsDriver graphicsdriver.Graphics, dst []byte, region image.Rectangle, uniforms [graphicsdriver.NV12UniformDwordCount]uint32) error {
	if !i.nv12 {
		panic("atlas: ReadPixelsNV12 is for an NV12 image")
	}
	w, h := region.Dx(), region.Dy()
	if l := 4 * w * h; len(dst) != l {
		panic(fmt.Sprintf("atlas: len(dst) must be %d but %d at ReadPixelsNV12", l, len(dst)))
	}
	if region.Empty() {
		return nil
	}
	if !region.In(image.Rect(0, 0, i.width, i.height)) {
		panic(fmt.Sprintf("atlas: region %v is out of the %dx%d image at ReadPixelsNV12", region, i.width, i.height))
	}

	// Each call below takes backendsM by itself: none is made with it held. Outside a frame the
	// draw is deferred, and the read runs it with whatever else was, as any read does.
	tmp := NewImage(w, h, ImageTypeUnmanaged)
	defer tmp.Deallocate()

	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(
		vs[:],
		0, 0, float32(w), float32(h),
		float32(region.Min.X), float32(region.Min.Y), float32(region.Max.X), float32(region.Max.Y),
		1, 1, 1, 1,
	)
	dr := image.Rect(0, 0, w, h)
	tmp.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{i},
		vs[:],
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		[graphics.ShaderSrcImageCount]image.Rectangle{region},
		NV12Shader(builtinshader.FilterNearest, builtinshader.AddressUnsafe),
		uniforms[:],
	)
	_, err := tmp.ReadPixels(graphicsDriver, dst, dr)
	return err
}

// ExternalTarget is the driver's image of a destination of DrawExternally, as f sees it.
type ExternalTarget struct {
	Image graphicsdriver.Image
	// Origin is where the destination's top-left pixel is in Image.
	Origin image.Point
	// InternalWidth and InternalHeight are the size Image draws at.
	InternalWidth, InternalHeight int
}

// DrawExternally runs f on the render thread with the driver, after every draw queued so far, and
// waits for it. f makes its own driver calls, which a remote app's replay is; it may draw to dst,
// given to it as target, behind the back of every cache of dst's, which the caller resets. dst is
// nil or an image off the atlas, which stays where it is: a page would move it under f's draws.
// It must be called inside a frame.
func DrawExternally(graphicsDriver graphicsdriver.Graphics, dst *Image, f func(g graphicsdriver.Graphics, target *ExternalTarget) error) error {
	if dst == nil {
		return DrawExternallyMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []*ExternalTarget) error {
			return f(g, nil)
		})
	}
	return DrawExternallyMulti(graphicsDriver, []*Image{dst}, func(g graphicsdriver.Graphics, targets []*ExternalTarget) error {
		return f(g, targets[0])
	})
}

// DrawExternallyMulti is like DrawExternally for multiple unmanaged destination images in one
// render-thread command-queue flush. targets matches dsts index-for-index.
func DrawExternallyMulti(graphicsDriver graphicsdriver.Graphics, dsts []*Image, f func(g graphicsdriver.Graphics, targets []*ExternalTarget) error) error {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		return errors.New("atlas: DrawExternally must be called inside a frame")
	}
	flushDeferred()

	if len(dsts) == 0 {
		return graphicscommand.RunExternalMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []graphicsdriver.Image) error {
			return f(g, nil)
		})
	}

	for _, dst := range dsts {
		if dst != nil && dst.imageType != ImageTypeUnmanaged {
			return errors.New("atlas: DrawExternally draws to an unmanaged image alone")
		}
	}
	backends := make([]*graphicscommand.Image, len(dsts))
	origins := make([]image.Point, len(dsts))
	ws := make([]int, len(dsts))
	hs := make([]int, len(dsts))
	for i, dst := range dsts {
		if dst == nil {
			continue
		}
		// Allocated now if it is not yet, as a draw to it would be.
		dst.ensureIsolatedFromSource(nil)
		b := dst.backend.backendImage
		backends[i] = b
		origins[i] = dst.regionWithPadding().Min
		ws[i], hs[i] = b.InternalSize()
	}
	return graphicscommand.RunExternalMulti(graphicsDriver, backends, func(g graphicsdriver.Graphics, imgs []graphicsdriver.Image) error {
		targets := make([]*ExternalTarget, len(imgs))
		for i, img := range imgs {
			if img == nil {
				continue
			}
			targets[i] = &ExternalTarget{Image: img, Origin: origins[i], InternalWidth: ws[i], InternalHeight: hs[i]}
		}
		return f(g, targets)
	})
}
