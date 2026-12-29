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

package host_test

import (
	"errors"
	"image"
	"image/color"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/remote/fakedriver"
	"github.com/ironpark/ggfx/internal/render"
)

// Compile-time assertions freezing the exported Issue #8 external texture Go API signatures.
var (
	_ func() host.IOSurfaceInfo                                    = host.QueryIOSurfaceInfo
	_ func() host.D3DExternalInfo                                  = host.QueryD3DExternalInfo
	_ func(ggfx.IOSurfaceDesc, func()) (*ggfx.Image, error)        = ggfx.NewExternalIOSurfaceImage
	_ func(ggfx.D3DSharedTextureDesc, func()) (*ggfx.Image, error) = ggfx.NewExternalD3DTextureImage
)

// The NV12 API: the matrix and the range of the three descriptors, and their constants.
var (
	_ = ggfx.IOSurfaceDesc{YUVMatrix: ggfx.YUVMatrixBT709, YUVRange: ggfx.YUVRangeLimited}
	_ = ggfx.D3DSharedTextureDesc{YUVMatrix: ggfx.YUVMatrixBT601, YUVRange: ggfx.YUVRangeFull}
	_ = ggfx.DMABufDesc{YUVMatrix: ggfx.YUVMatrixBT2020, YUVRange: ggfx.YUVRangeDefault}
	_ = [1]struct{}{}[ggfx.YUVMatrixDefault]
	_ = [1]struct{}{}[ggfx.YUVRangeDefault]
)

func TestExternalAPITypesAndValidation(t *testing.T) {
	var ioInfo host.IOSurfaceInfo
	_ = ioInfo.Available
	_ = ioInfo.PixelFormats
	_ = ioInfo.SupportsOpaque
	_ = ioInfo.SupportsSharedEvent
	_ = ioInfo.MaxImageSize

	var d3dInfo host.D3DExternalInfo
	_ = d3dInfo.Available
	_ = d3dInfo.D3DVersion
	_ = d3dInfo.AdapterLUIDLow
	_ = d3dInfo.AdapterLUIDHigh
	_ = d3dInfo.DXGIFormats
	_ = d3dInfo.SupportsFence
	_ = d3dInfo.SupportsOpaqueSwizzle
	_ = d3dInfo.MaxImageSize

	ioCalled := false
	if img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{}, func() { ioCalled = true }); err == nil || img != nil {
		t.Fatalf("NewExternalIOSurfaceImage(zero) = (%v, %v), want error", img, err)
	}
	if ioCalled {
		t.Fatal("onRelease must not be called when NewExternalIOSurfaceImage fails validation")
	}

	d3dCalled := false
	if img, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{}, func() { d3dCalled = true }); err == nil || img != nil {
		t.Fatalf("NewExternalD3DTextureImage(zero) = (%v, %v), want error", img, err)
	}
	if d3dCalled {
		t.Fatal("onRelease must not be called when NewExternalD3DTextureImage fails validation")
	}

	// A matrix or a range that is no constant is refused for any image, before anything is
	// imported: the format of the image is not known yet.
	var yuvCalled bool
	for name, imp := range map[string]func() (*ggfx.Image, error){
		"IOSurface matrix": func() (*ggfx.Image, error) {
			return ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 1, YUVMatrix: ggfx.YUVMatrixBT2020 + 1}, func() { yuvCalled = true })
		},
		"IOSurface range": func() (*ggfx.Image, error) {
			return ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 1, YUVRange: ggfx.YUVRangeFull + 1}, func() { yuvCalled = true })
		},
		"D3D matrix": func() (*ggfx.Image, error) {
			return ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 1, YUVMatrix: 200}, func() { yuvCalled = true })
		},
		"D3D range": func() (*ggfx.Image, error) {
			return ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 1, YUVRange: 200}, func() { yuvCalled = true })
		},
	} {
		img, err := imp()
		if err == nil || img != nil {
			t.Errorf("%s: the import gave (%v, %v), want an error", name, img, err)
		} else if !strings.Contains(err.Error(), "YUV") {
			t.Errorf("%s: the error is %q, want one about the YUV matrix or range", name, err)
		}
	}
	if yuvCalled {
		t.Fatal("onRelease must not be called when an import fails validation")
	}
}

// fakeExternalDriver wraps fakedriver.Graphics with IOSurfaceImporter, D3DTextureImporter, and
// ExternalReleasePoller backed by graphicsdriver.ExternalReleaseDispatcher.
type fakeExternalDriver struct {
	*fakedriver.Graphics

	mu         sync.Mutex
	busy       bool
	closed     bool
	live       map[*fakeExternalImage]struct{}
	retired    []*fakeExternalImage
	ioFormats  []uint32
	d3dFormats []uint32
	importW    int
	importH    int

	dispatcher      graphicsdriver.ExternalReleaseDispatcher
	disposals       atomic.Int64
	liveOSResources atomic.Int64
	drawsFromExt    atomic.Int64

	// What is counted of the NV12 frames (see fakeNV12Handle).
	nv12Draws      atomic.Int64
	nv12BadDraws   atomic.Int64
	nv12PlaneReads atomic.Int64
	nv12Releases   atomic.Int64
}

type fakeExternalImage struct {
	d         *fakeExternalDriver
	width     int
	height    int
	pixels    []byte
	onRelease func()
	released  bool

	// chromaOf is the Y plane of the NV12 frame this image is the chroma plane of, and chroma
	// the chroma plane of the frame this image is the Y plane of.
	chromaOf, chroma *fakeExternalImage
}

// fakeNV12Handle is the first of the handles the fake driver imports as an NV12 frame: two
// images, Y and chroma, each disposed and retired by itself, and a frame that is released once,
// after both are.
const fakeNV12Handle uintptr = 0x4e560000

func (i *fakeExternalImage) isNV12Plane() bool {
	return i.chromaOf != nil || i.chroma != nil
}

func newFakeExternalDriver(w, h int) *fakeExternalDriver {
	return &fakeExternalDriver{
		Graphics:   fakedriver.New(),
		live:       make(map[*fakeExternalImage]struct{}),
		ioFormats:  []uint32{graphicsdriver.IOSurfacePixelFormatBGRA, graphicsdriver.IOSurfacePixelFormatRGBA},
		d3dFormats: []uint32{graphicsdriver.DXGIFormatB8G8R8A8UNorm, graphicsdriver.DXGIFormatB8G8R8X8UNorm, graphicsdriver.DXGIFormatR8G8B8A8UNorm},
		importW:    w,
		importH:    h,
	}
}

func (i *fakeExternalImage) releaseLocked() func() {
	if i.released {
		return nil
	}
	i.released = true
	delete(i.d.live, i)
	i.d.liveOSResources.Add(-1)
	fn := i.onRelease
	i.onRelease = nil
	return fn
}

func (i *fakeExternalImage) Dispose() {
	i.d.mu.Lock()
	i.d.disposals.Add(1)
	if !i.d.busy {
		fn := i.releaseLocked()
		i.d.mu.Unlock()
		i.d.dispatcher.DispatchOne(fn)
		return
	}
	i.d.retired = append(i.d.retired, i)
	i.d.mu.Unlock()
}

func (i *fakeExternalImage) ReadPixels(args []graphicsdriver.PixelsArgs) error {
	if i.isNV12Plane() {
		i.d.nv12PlaneReads.Add(1)
		return errors.New("fakeExternalImage: a plane of an NV12 image cannot be read")
	}
	bounds := image.Rect(0, 0, i.width, i.height)
	for _, a := range args {
		if !a.Region.In(bounds) {
			return errors.New("fakeExternalImage: ReadPixels region out of authoritative bounds")
		}
		for y := a.Region.Min.Y; y < a.Region.Max.Y; y++ {
			srcOff := (y*i.width + a.Region.Min.X) * 4
			dstOff := ((y - a.Region.Min.Y) * a.Region.Dx()) * 4
			copy(a.Pixels[dstOff:dstOff+a.Region.Dx()*4], i.pixels[srcOff:srcOff+a.Region.Dx()*4])
		}
	}
	return nil
}

func (i *fakeExternalImage) WritePixels([]graphicsdriver.PixelsArgs) error {
	return errors.New("fakeExternalImage: cannot write to external image")
}

func (i *fakeExternalImage) ClearDepth(float32, image.Rectangle) error {
	return nil
}

func (d *fakeExternalDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if _, isExtDst := dst.(*fakeExternalImage); isExtDst {
		return errors.New("fakeExternalDriver: cannot draw into external image")
	}
	hasExtSrc := false
	for k, s := range srcs {
		p, ok := s.(*fakeExternalImage)
		if !ok {
			continue
		}
		hasExtSrc = true
		if !p.isNV12Plane() {
			continue
		}
		// A draw from an NV12 image has its Y plane first, and its chroma plane next.
		switch uv, _ := srcs[1].(*fakeExternalImage); {
		case k == 0 && p.chroma != nil && uv == p.chroma && len(uniforms) == graphics.PreservedUniformDwordCount+graphicsdriver.NV12UniformDwordCount:
			d.nv12Draws.Add(1)
		case k == 1 && p.chromaOf != nil && srcs[0] == graphicsdriver.Image(p.chromaOf):
		default:
			d.nv12BadDraws.Add(1)
		}
	}
	if hasExtSrc {
		d.drawsFromExt.Add(1)
		return nil
	}
	return d.Graphics.DrawTriangles(dst, srcs, shader, dstRegions, indexOffset, blend, renderState, uniforms, versions)
}

func (d *fakeExternalDriver) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return graphicsdriver.IOSurfaceInfo{}
	}
	// Intentionally return internal slice directly to verify host.QueryIOSurfaceInfo clones it.
	return graphicsdriver.IOSurfaceInfo{
		Available:           true,
		PixelFormats:        d.ioFormats,
		SupportsOpaque:      true,
		SupportsSharedEvent: false,
		MaxImageSize:        fakedriver.MaxImageSize,
	}
}

func (d *fakeExternalDriver) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return graphicsdriver.D3DExternalInfo{}
	}
	// Intentionally return internal slice directly to verify host.QueryD3DExternalInfo clones it.
	return graphicsdriver.D3DExternalInfo{
		Available:             true,
		D3DVersion:            12,
		AdapterLUIDLow:        0xCAFEBABE,
		AdapterLUIDHigh:       0x00000002,
		DXGIFormats:           d.d3dFormats,
		SupportsFence:         true,
		SupportsOpaqueSwizzle: true,
		MaxImageSize:          fakedriver.MaxImageSize,
	}
}

func (d *fakeExternalDriver) newExtImage(onRelease func()) *fakeExternalImage {
	w, h := d.importW, d.importH
	pix := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			off := (y*w + x) * 4
			pix[off+0] = byte((x*5 + 17) & 0xff)
			pix[off+1] = byte((y*9 + 34) & 0xff)
			pix[off+2] = byte(((x+y)*3 + 51) & 0xff)
			pix[off+3] = 0xff
		}
	}
	img := &fakeExternalImage{
		d:         d,
		width:     w,
		height:    h,
		pixels:    pix,
		onRelease: onRelease,
	}
	d.mu.Lock()
	d.live[img] = struct{}{}
	d.liveOSResources.Add(1)
	d.mu.Unlock()
	return img
}

// A fake that no longer has the methods of the importers would not be one, without a word.
var (
	_ graphicsdriver.IOSurfaceImporter  = (*fakeExternalDriver)(nil)
	_ graphicsdriver.D3DTextureImporter = (*fakeExternalDriver)(nil)
)

// newNV12Result imports an NV12 frame of the size the driver imports.
func (d *fakeExternalDriver) newNV12Result(onRelease func()) graphicsdriver.ExternalImageResult {
	planes := new(atomic.Int64)
	planes.Store(2)
	released := func() {
		if planes.Add(-1) != 0 {
			return
		}
		d.nv12Releases.Add(1)
		if onRelease != nil {
			onRelease()
		}
	}
	y, uv := d.newExtImage(released), d.newExtImage(released)
	d.mu.Lock()
	uv.width, uv.height = (d.importW+1)/2, (d.importH+1)/2
	y.chroma, uv.chromaOf = uv, y
	d.mu.Unlock()
	return graphicsdriver.ExternalImageResult{
		Image: y, UVImage: uv,
		Width: d.importW, Height: d.importH, UVWidth: uv.width, UVHeight: uv.height,
	}
}

func (d *fakeExternalDriver) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateIOSurfaceDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	if desc.Surface >= fakeNV12Handle {
		return d.newNV12Result(onRelease), nil
	}
	return graphicsdriver.ExternalImageResult{Image: d.newExtImage(onRelease), Width: d.importW, Height: d.importH}, nil
}

func (d *fakeExternalDriver) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	if desc.Handle >= fakeNV12Handle {
		return d.newNV12Result(onRelease), nil
	}
	return graphicsdriver.ExternalImageResult{Image: d.newExtImage(onRelease), Width: d.importW, Height: d.importH}, nil
}

func (d *fakeExternalDriver) PollExternalReleases() error {
	d.mu.Lock()
	if d.closed || d.busy {
		d.mu.Unlock()
		return nil
	}
	var cbs []func()
	for _, img := range d.retired {
		if fn := img.releaseLocked(); fn != nil {
			cbs = append(cbs, fn)
		}
	}
	d.retired = nil
	d.mu.Unlock()

	d.dispatcher.Dispatch(cbs)
	return nil
}

func (d *fakeExternalDriver) SubmitWouldWait() bool { return false }

func (d *fakeExternalDriver) setBusy(busy bool) {
	d.mu.Lock()
	d.busy = busy
	d.mu.Unlock()
}

// Close drains all remaining retired and live external image release callbacks via dispatcher
// WITHOUT waiting on them (preventing deadlock when callbacks re-enter host/ggfx).
func (d *fakeExternalDriver) Close() error {
	d.mu.Lock()
	d.closed = true
	var cbs []func()
	for _, img := range d.retired {
		if fn := img.releaseLocked(); fn != nil {
			cbs = append(cbs, fn)
		}
	}
	d.retired = nil
	for img := range d.live {
		if fn := img.releaseLocked(); fn != nil {
			cbs = append(cbs, fn)
		}
	}
	d.mu.Unlock()

	d.dispatcher.Dispatch(cbs)
	return d.Graphics.Close()
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestExternalLifecycleContract(t *testing.T) {
	if os.Getenv(subprocessEnv) != "" {
		t.Skip("already inside subprocess")
	}
	t.Run("MultiThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestExternalLifecycleMultiThreadSubprocess")
	})
	t.Run("SingleThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestExternalLifecycleSingleThreadSubprocess")
	})
	t.Run("NV12MultiThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestExternalNV12LifecycleMultiThreadSubprocess")
	})
	t.Run("NV12SingleThread", func(t *testing.T) {
		runSubprocess(t, "lifecycle", "TestExternalNV12LifecycleSingleThreadSubprocess")
	})
}

func TestExternalNV12LifecycleMultiThreadSubprocess(t *testing.T) {
	testExternalNV12Lifecycle(t, false)
}

func TestExternalNV12LifecycleSingleThreadSubprocess(t *testing.T) {
	testExternalNV12Lifecycle(t, true)
}

// An NV12 image, of two planes, lives as one image through Init, frames, reads between frames,
// deallocation and Terminate: both planes are disposed, and its onRelease is called once.
func testExternalNV12Lifecycle(t *testing.T, singleThread bool) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const w, h = 17, 9
	drv := newFakeExternalDriver(w, h)
	if err := render.SetDriver(drv, render.GraphicsLibraryAuto); err != nil {
		t.Fatalf("render.SetDriver: %v", err)
	}
	if err := host.Init(&host.Options{SingleThread: singleThread}); err != nil {
		t.Fatalf("host.Init: %v", err)
	}
	// settle polls, as an app with one thread does, until cond holds.
	settle := func(what string, cond func() bool) {
		t.Helper()
		waitUntil(t, what, func() bool {
			if _, err := host.PollReleases(); err != nil {
				t.Fatalf("PollReleases: %v", err)
			}
			return cond()
		})
	}

	var ioRel, d3dRel atomic.Int64
	ioImg, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: fakeNV12Handle, YUVMatrix: ggfx.YUVMatrixBT601, YUVRange: ggfx.YUVRangeFull}, func() { ioRel.Add(1) })
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage: %v", err)
	}
	d3dImg, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: fakeNV12Handle + 1}, func() { d3dRel.Add(1) })
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage: %v", err)
	}
	// Two planes each.
	if got := drv.liveOSResources.Load(); got != 4 {
		t.Fatalf("liveOSResources after two NV12 imports = %d, want 4", got)
	}

	for name, img := range map[string]*ggfx.Image{"IOSurface": ioImg, "D3D": d3dImg} {
		// An odd size, as an IOSurface may have, and the format of what is drawn and read.
		if got, want := img.Bounds(), image.Rect(0, 0, w, h); got != want {
			t.Fatalf("%s: Bounds() = %v, want %v", name, got, want)
		}
		if got := img.Format(); got != ggfx.PixelFormatRGBA {
			t.Fatalf("%s: Format() = %v, want PixelFormatRGBA", name, got)
		}
		// It is read-only, as any external image is.
		func() {
			defer func() {
				if got, _ := recover().(string); !strings.Contains(got, "external image") {
					t.Fatalf("%s: Fill recovered %q, want a panic about an external image", name, got)
				}
			}()
			img.Fill(color.White)
		}()
	}

	// Drawn in a frame, alone and among RGBA images, whole and in part.
	rgba := ggfx.NewImage(w, h)
	rgba.Fill(color.White)
	f, err := host.BeginFrame()
	if err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	dst := ggfx.NewImage(4*w, 2*h)
	dst.DrawImage(ioImg, nil)
	op := &ggfx.DrawImageOptions{Filter: ggfx.FilterLinear}
	op.GeoM.Scale(2, 2)
	dst.DrawImage(d3dImg.SubImage(image.Rect(1, 1, 9, 7)).(*ggfx.Image), op)
	dst.DrawImages([]ggfx.ImageDraw{{Image: rgba}, {Image: ioImg, X: w}, {Image: rgba, X: 2 * w}, {Image: d3dImg, X: 3 * w}}, nil)
	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0, SrcX: -4, SrcY: -4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: w, DstY: 0, SrcX: w + 4, SrcY: -4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: 0, DstY: h, SrcX: -4, SrcY: h + 4, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	dst.DrawTriangles(vs, []uint16{0, 1, 2}, ioImg, &ggfx.DrawTrianglesOptions{Address: ggfx.AddressRepeat, Filter: ggfx.FilterPixelated})
	if err := f.End(); err != nil {
		t.Fatalf("End: %v", err)
	}
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := drv.nv12Draws.Load(); got != 5 {
		t.Fatalf("%d draws from both planes of an NV12 image reached the driver, want 5", got)
	}

	// A shader of the user's cannot have it as a source.
	shader, err := ggfx.NewShader([]byte("fn fragment(v: Vertex) -> vec4f {\n\treturn src0_at(v.src_pos);\n}\n"))
	if err != nil {
		t.Fatalf("NewShader: %v", err)
	}
	func() {
		defer func() {
			const want = "ggfx: DrawRectShader cannot sample an NV12 external image directly; draw it to an RGBA image first"
			if got, _ := recover().(string); got != want {
				t.Fatalf("DrawRectShader recovered %q, want %q", got, want)
			}
		}()
		dst.DrawRectShader(w, h, shader, &ggfx.DrawRectShaderOptions{Images: [4]*ggfx.Image{ioImg}})
	}()
	shader.Deallocate()

	// Read between frames: a draw to an image of its own, which neither waits for a frame nor
	// reads a plane.
	runWithTimeout(t, 5*time.Second, func() {
		_ = ioImg.At(w-1, h-1)
		_ = d3dImg.RGBA64At(0, 0)
		ioImg.ReadPixels(make([]byte, 4*w*h))
		d3dImg.SubImage(image.Rect(3, 3, 8, 6)).(*ggfx.Image).ReadPixels(make([]byte, 4*5*3))
	})
	if got := drv.nv12Draws.Load(); got != 9 {
		t.Fatalf("%d draws after the four reads, want 9: a read is a draw", got)
	}
	if got := drv.nv12PlaneReads.Load(); got != 0 {
		t.Fatalf("%d reads of a plane were tried", got)
	}
	if got := drv.nv12BadDraws.Load(); got != 0 {
		t.Fatalf("%d draws had the planes of an NV12 image wrong", got)
	}
	dst.Deallocate()
	rgba.Deallocate()

	// Deallocated while the GPU uses it: both planes go to the driver, and nothing is released.
	drv.setBusy(true)
	disposals := drv.disposals.Load()
	ioImg.Deallocate()
	ioImg.Deallocate()
	settle("both planes of the deallocated image to be disposed", func() bool { return drv.disposals.Load() == disposals+2 })
	if got := ioRel.Load(); got != 0 {
		t.Fatalf("onRelease was called %d times while the GPU used the image", got)
	}
	if got := drv.liveOSResources.Load(); got != 4 {
		t.Fatalf("liveOSResources while the GPU is busy = %d, want 4", got)
	}
	drv.setBusy(false)
	settle("the deallocated image to be released", func() bool { return ioRel.Load() == 1 && drv.liveOSResources.Load() == 2 })

	// Without an onRelease, and never drawn.
	nilImg, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: fakeNV12Handle + 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nilImg.Deallocate()
	settle("the image without an onRelease to be released", func() bool {
		return drv.nv12Releases.Load() == 2 && drv.liveOSResources.Load() == 2
	})

	// Terminate releases what is left: one image that is alive, and one deallocated while the
	// GPU is busy.
	drv.setBusy(true)
	var termRel atomic.Int64
	late, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: fakeNV12Handle + 3}, func() { termRel.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	late.Deallocate()
	runWithTimeout(t, 5*time.Second, func() {
		if err := host.Terminate(); err != nil {
			t.Errorf("host.Terminate: %v", err)
		}
	})
	drv.dispatcher.Wait()

	if got := d3dRel.Load(); got != 1 {
		t.Fatalf("onRelease of the image alive at Terminate was called %d times, want 1", got)
	}
	if got := termRel.Load(); got != 1 {
		t.Fatalf("onRelease of the image deallocated before Terminate was called %d times, want 1", got)
	}
	if got := ioRel.Load(); got != 1 {
		t.Fatalf("onRelease of the first image was called %d times, want 1", got)
	}
	if got := drv.nv12Releases.Load(); got != 4 {
		t.Fatalf("%d NV12 frames were released, want 4", got)
	}
	if got := drv.liveOSResources.Load(); got != 0 {
		t.Fatalf("liveOSResources after Terminate = %d, want 0", got)
	}
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: fakeNV12Handle + 9}, nil); err == nil {
		t.Fatal("an import after Terminate gave an image")
	}
}

func TestExternalLifecycleMultiThreadSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const (
		oddW = 17
		oddH = 9
	)

	// 1. Pre-Init queries return zero and imports fail without calling onRelease.
	if info := host.QueryIOSurfaceInfo(); info.Available {
		t.Fatalf("pre-Init QueryIOSurfaceInfo() = %+v, want zero", info)
	}
	if info := host.QueryD3DExternalInfo(); info.Available {
		t.Fatalf("pre-Init QueryD3DExternalInfo() = %+v, want zero", info)
	}
	preCalled := false
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 1}, func() { preCalled = true }); err == nil {
		t.Fatal("pre-Init NewExternalIOSurfaceImage = nil, want error")
	}
	if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 1}, func() { preCalled = true }); err == nil {
		t.Fatal("pre-Init NewExternalD3DTextureImage = nil, want error")
	}
	if preCalled {
		t.Fatal("onRelease called on pre-Init failure")
	}

	drv := newFakeExternalDriver(oddW, oddH)
	if err := render.SetDriver(drv, render.GraphicsLibraryAuto); err != nil {
		t.Fatalf("render.SetDriver: %v", err)
	}
	if err := host.Init(nil); err != nil {
		t.Fatalf("host.Init: %v", err)
	}

	// 2. Running queries return expected capabilities and defensively clone format slices.
	ioInfo1 := host.QueryIOSurfaceInfo()
	wantIOFormats := []uint32{graphicsdriver.IOSurfacePixelFormatBGRA, graphicsdriver.IOSurfacePixelFormatRGBA}
	if !ioInfo1.Available || !ioInfo1.SupportsOpaque || ioInfo1.SupportsSharedEvent || ioInfo1.MaxImageSize != fakedriver.MaxImageSize || !slices.Equal(ioInfo1.PixelFormats, wantIOFormats) {
		t.Fatalf("QueryIOSurfaceInfo() = %+v", ioInfo1)
	}
	ioInfo1.PixelFormats[0] = 0xDEADBEEF
	ioInfo2 := host.QueryIOSurfaceInfo()
	if !slices.Equal(ioInfo2.PixelFormats, wantIOFormats) {
		t.Fatalf("QueryIOSurfaceInfo() slice was not cloned: got %v, want %v", ioInfo2.PixelFormats, wantIOFormats)
	}

	d3dInfo1 := host.QueryD3DExternalInfo()
	wantD3DFormats := []uint32{graphicsdriver.DXGIFormatB8G8R8A8UNorm, graphicsdriver.DXGIFormatB8G8R8X8UNorm, graphicsdriver.DXGIFormatR8G8B8A8UNorm}
	if !d3dInfo1.Available || d3dInfo1.D3DVersion != 12 || d3dInfo1.AdapterLUIDLow != 0xCAFEBABE || d3dInfo1.AdapterLUIDHigh != 2 || !d3dInfo1.SupportsFence || !d3dInfo1.SupportsOpaqueSwizzle || d3dInfo1.MaxImageSize != fakedriver.MaxImageSize || !slices.Equal(d3dInfo1.DXGIFormats, wantD3DFormats) {
		t.Fatalf("QueryD3DExternalInfo() = %+v", d3dInfo1)
	}
	d3dInfo1.DXGIFormats[0] = 0xDEADBEEF
	d3dInfo2 := host.QueryD3DExternalInfo()
	if !slices.Equal(d3dInfo2.DXGIFormats, wantD3DFormats) {
		t.Fatalf("QueryD3DExternalInfo() slice was not cloned: got %v, want %v", d3dInfo2.DXGIFormats, wantD3DFormats)
	}

	// 3. Authoritative odd 17x9 dimensions, read-only guards, ClearDepth no-op, draw-from, and ReadPixels/At.
	verifyPublicImage := func(name string, img *ggfx.Image) {
		t.Helper()
		if got, want := img.Bounds(), image.Rect(0, 0, oddW, oddH); got != want {
			t.Fatalf("%s Bounds() = %v, want %v", name, got, want)
		}

		// ClearDepth must be a public no-op (not panic).
		img.ClearDepth(1.0)

		// All mutating operations must panic with "external image".
		other := ggfx.NewImage(4, 4)
		defer other.Deallocate()
		for opName, fn := range map[string]func(){
			"Fill":        func() { img.Fill(color.White) },
			"Clear":       func() { img.Clear() },
			"Set":         func() { img.Set(0, 0, color.White) },
			"WritePixels": func() { img.WritePixels(make([]byte, oddW*oddH*4)) },
			"DrawImage":   func() { img.DrawImage(other, nil) },
		} {
			func() {
				defer func() {
					got, _ := recover().(string)
					if !strings.Contains(got, "external image") {
						t.Fatalf("%s.%s recovered %q, want panic containing %q", name, opName, got, "external image")
					}
				}()
				fn()
			}()
		}

		// Drawing FROM the external image onto a regular image works.
		f, err := host.BeginFrame()
		if err != nil {
			t.Fatalf("BeginFrame: %v", err)
		}
		dst := ggfx.NewImage(oddW, oddH)
		dst.DrawImage(img, nil)
		if err := f.End(); err != nil {
			t.Fatalf("End: %v", err)
		}
		if _, err := host.Flush(false); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		dst.Deallocate()

		// At and ReadPixels on exact 17x9 bounds.
		wantBottomRight := color.RGBA{
			R: byte(((oddW-1)*5 + 17) & 0xff),
			G: byte(((oddH-1)*9 + 34) & 0xff),
			B: byte((((oddW-1)+(oddH-1))*3 + 51) & 0xff),
			A: 0xff,
		}
		if got := img.At(oddW-1, oddH-1); got != wantBottomRight {
			t.Fatalf("%s.At(%d, %d) = %v, want %v", name, oddW-1, oddH-1, got, wantBottomRight)
		}
		buf := make([]byte, oddW*oddH*4)
		img.ReadPixels(buf)
		off := ((oddH-1)*oddW + (oddW - 1)) * 4
		gotRGBA := color.RGBA{R: buf[off], G: buf[off+1], B: buf[off+2], A: buf[off+3]}
		if gotRGBA != wantBottomRight {
			t.Fatalf("%s.ReadPixels bottom-right = %v, want %v", name, gotRGBA, wantBottomRight)
		}
	}

	var ioRel, d3dRel atomic.Int64
	ioImg, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x100, Opaque: true}, func() { ioRel.Add(1) })
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage: %v", err)
	}
	verifyPublicImage("IOSurface", ioImg)
	ioImg.Deallocate()

	d3dImg, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0x200, Fence: 0x300, FenceValue: 1, Opaque: true}, func() { d3dRel.Add(1) })
	if err != nil {
		t.Fatalf("NewExternalD3DTextureImage: %v", err)
	}
	verifyPublicImage("D3D", d3dImg)
	d3dImg.Deallocate()

	waitUntil(t, "IOSurface and D3D releases", func() bool {
		return ioRel.Load() == 1 && d3dRel.Load() == 1 && drv.liveOSResources.Load() == 0
	})
	if drv.drawsFromExt.Load() < 2 {
		t.Fatalf("drawsFromExt = %d, want >= 2", drv.drawsFromExt.Load())
	}

	// 4. Nil onRelease outside frame auto-reclaims native OS resources without another frame.
	drv.setBusy(true)
	nilIO, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x101}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nilD3D, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0x201}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nilIO.Deallocate()
	nilD3D.Deallocate()
	waitUntil(t, "nil-callback disposals flushed while GPU busy", func() bool {
		return drv.disposals.Load() >= 4
	})
	drv.setBusy(false)
	waitUntil(t, "nil-callback OS resources reclaimed", func() bool {
		return drv.liveOSResources.Load() == 0
	})

	// 5. Reentrant import inside onRelease works without deadlock.
	var reentrantDone atomic.Int64
	var cb func()
	cb = func() {
		if reentrantDone.Add(1) < 3 {
			next, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: uintptr(0x500 + reentrantDone.Load())}, cb)
			if err != nil {
				t.Errorf("reentrant NewExternalIOSurfaceImage: %v", err)
				return
			}
			next.Deallocate()
		}
	}
	first, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x500}, cb)
	if err != nil {
		t.Fatal(err)
	}
	first.Deallocate()
	waitUntil(t, "reentrant import chain", func() bool {
		return reentrantDone.Load() == 3 && drv.liveOSResources.Load() == 0
	})

	// 6. Terminate/Close drains live + retired images whose onRelease callbacks re-enter host/ggfx
	// without deadlocking on lifecycleM.
	drv.setBusy(true)
	var termCallbacks atomic.Int64
	var termCallbackErrs atomic.Int64
	makeTermCallback := func() func() {
		return func() {
			// Re-enter host and ggfx APIs while/after Terminate runs.
			if info := host.QueryIOSurfaceInfo(); info.Available {
				termCallbackErrs.Add(1)
			}
			if info := host.QueryD3DExternalInfo(); info.Available {
				termCallbackErrs.Add(1)
			}
			if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x999}, nil); err == nil {
				termCallbackErrs.Add(1)
			}
			if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0x999}, nil); err == nil {
				termCallbackErrs.Add(1)
			}
			termCallbacks.Add(1)
		}
	}
	// Two left live at Terminate, one deallocated while GPU busy.
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x701}, makeTermCallback()); err != nil {
		t.Fatal(err)
	}
	if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 0x702}, makeTermCallback()); err != nil {
		t.Fatal(err)
	}
	deallocBeforeTerm, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0x703}, makeTermCallback())
	if err != nil {
		t.Fatal(err)
	}
	deallocBeforeTerm.Deallocate()

	runWithTimeout(t, 5*time.Second, func() {
		if err := host.Terminate(); err != nil {
			t.Errorf("host.Terminate: %v", err)
		}
	})
	drv.dispatcher.Wait()

	if got := termCallbacks.Load(); got != 3 {
		t.Fatalf("Terminate drained %d callbacks, want 3", got)
	}
	if got := termCallbackErrs.Load(); got != 0 {
		t.Fatalf("reentrant callbacks during Terminate observed %d unexpected running-state responses", got)
	}
	if got := drv.liveOSResources.Load(); got != 0 {
		t.Fatalf("liveOSResources after Terminate = %d, want 0", got)
	}

	// 7. Post-Terminate queries return zero and imports fail without calling onRelease.
	if info := host.QueryIOSurfaceInfo(); info.Available {
		t.Fatalf("post-Terminate QueryIOSurfaceInfo() = %+v, want zero", info)
	}
	if info := host.QueryD3DExternalInfo(); info.Available {
		t.Fatalf("post-Terminate QueryD3DExternalInfo() = %+v, want zero", info)
	}
	postCalled := false
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 1}, func() { postCalled = true }); err == nil {
		t.Fatal("post-Terminate NewExternalIOSurfaceImage = nil, want error")
	}
	if _, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 1}, func() { postCalled = true }); err == nil {
		t.Fatal("post-Terminate NewExternalD3DTextureImage = nil, want error")
	}
	if postCalled {
		t.Fatal("onRelease called on post-Terminate failure")
	}
}

func TestExternalLifecycleSingleThreadSubprocess(t *testing.T) {
	if os.Getenv(subprocessEnv) != "lifecycle" {
		t.Skip("subprocess helper")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	drv := newFakeExternalDriver(17, 9)
	if err := render.SetDriver(drv, render.GraphicsLibraryAuto); err != nil {
		t.Fatalf("render.SetDriver: %v", err)
	}
	if err := host.Init(&host.Options{SingleThread: true}); err != nil {
		t.Fatalf("host.Init(SingleThread): %v", err)
	}

	drv.setBusy(true)
	var relCount atomic.Int64
	ioImg, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 1}, func() { relCount.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	d3dImg, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 2}, func() { relCount.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	nilIO, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nilD3D, err := ggfx.NewExternalD3DTextureImage(ggfx.D3DSharedTextureDesc{Handle: 4}, nil)
	if err != nil {
		t.Fatal(err)
	}

	ioImg.Deallocate()
	d3dImg.Deallocate()
	nilIO.Deallocate()
	nilD3D.Deallocate()

	pending, err := host.PollReleases()
	if err != nil || pending != 4 {
		t.Fatalf("PollReleases while GPU busy = (%d, %v), want (4, nil)", pending, err)
	}
	if drv.disposals.Load() != 4 {
		t.Fatalf("disposals after PollReleases = %d, want 4", drv.disposals.Load())
	}

	drv.setBusy(false)
	if _, err := host.PollReleases(); err != nil {
		t.Fatalf("PollReleases after GPU idle: %v", err)
	}
	drv.dispatcher.Wait()

	pending, err = host.PollReleases()
	if err != nil || pending != 0 {
		t.Fatalf("PollReleases after retirement = (%d, %v), want (0, nil)", pending, err)
	}
	if relCount.Load() != 2 {
		t.Fatalf("relCount = %d, want 2", relCount.Load())
	}
	if drv.liveOSResources.Load() != 0 {
		t.Fatalf("liveOSResources = %d, want 0", drv.liveOSResources.Load())
	}

	if err := host.Terminate(); err != nil {
		t.Fatalf("host.Terminate: %v", err)
	}
}
