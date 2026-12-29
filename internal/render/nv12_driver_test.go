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

package render

import (
	"errors"
	"fmt"
	"image"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// NV12TestFrame is the content of an NV12 frame a test imports: Width x Height samples of Y, and
// one (Cb, Cr) for each 2x2 block of them. Matrix and Range are what the driver finds on the
// frame, as that of macOS does on an IOSurface, and the defaults where it finds nothing.
type NV12TestFrame struct {
	Width, Height int
	Matrix        graphicsdriver.YUVMatrix
	Range         graphicsdriver.YUVRange

	y  []byte // Width * Height
	uv []byte // 2 * UVWidth * UVHeight
}

// NewNV12TestFrame returns a frame whose samples vary from each pixel to the next, in both
// planes, so that a read of a wrong texel shows.
func NewNV12TestFrame(width, height int, m graphicsdriver.YUVMatrix, r graphicsdriver.YUVRange) *NV12TestFrame {
	f := &NV12TestFrame{Width: width, Height: height, Matrix: m, Range: r}
	f.y = make([]byte, width*height)
	for y := range height {
		for x := range width {
			f.y[y*width+x] = byte(16 + (x*37+y*91)%220)
		}
	}
	uvW, uvH := f.UVSize()
	f.uv = make([]byte, 2*uvW*uvH)
	for y := range uvH {
		for x := range uvW {
			f.uv[2*(y*uvW+x)] = byte(16 + (x*53+y*29)%225)
			f.uv[2*(y*uvW+x)+1] = byte(16 + (x*17+y*71+100)%225)
		}
	}
	return f
}

// UVSize returns the size of the chroma plane: half that of the frame, rounded up.
func (f *NV12TestFrame) UVSize() (int, int) {
	return (f.Width + 1) / 2, (f.Height + 1) / 2
}

// SetBlock sets the samples of the 2x2 block of pixels at (2*bx, 2*by).
func (f *NV12TestFrame) SetBlock(bx, by int, y, cb, cr byte) {
	uvW, _ := f.UVSize()
	for dy := range 2 {
		for dx := range 2 {
			if x, yy := 2*bx+dx, 2*by+dy; x < f.Width && yy < f.Height {
				f.y[yy*f.Width+x] = y
			}
		}
	}
	f.uv[2*(by*uvW+bx)], f.uv[2*(by*uvW+bx)+1] = cb, cr
}

// NV12Reference is how a draw of a frame is expected to come out: the NV12 shaders, in Go.
type NV12Reference struct {
	Frame   *NV12TestFrame
	Matrix  graphicsdriver.YUVMatrix
	Range   graphicsdriver.YUVRange
	Region  image.Rectangle // the source region of the draw
	Filter  builtinshader.Filter
	Address builtinshader.Address
	// Scale is how many pixels of the destination a pixel of the source covers, in X and Y: what
	// the pixelated filter takes from the derivatives. The other filters ignore it.
	Scale [2]float64
}

func (r *NV12Reference) tap(px, py float64) [3]float64 {
	f := r.Frame
	uvW, uvH := f.UVSize()
	u := graphicsdriver.NV12Uniforms(r.Matrix, r.Range, r.Region, uvW, uvH)
	minU, minV := float64(math.Float32frombits(u[12])), float64(math.Float32frombits(u[13]))
	maxU, maxV := float64(math.Float32frombits(u[14])), float64(math.Float32frombits(u[15]))

	ox, oy := float64(r.Region.Min.X), float64(r.Region.Min.Y)
	qx := math.Min(math.Max(px, ox), math.Max(ox, ox+float64(r.Region.Dx())-1))
	qy := math.Min(math.Max(py, oy), math.Max(oy, oy+float64(r.Region.Dy())-1))
	cx := int(math.Min(math.Max(qx*0.5, minU), maxU))
	cy := int(math.Min(math.Max(qy*0.5, minV), maxV))
	return [3]float64{
		float64(f.y[int(qy)*f.Width+int(qx)]) / 255,
		float64(f.uv[2*(cy*uvW+cx)]) / 255,
		float64(f.uv[2*(cy*uvW+cx)+1]) / 255,
	}
}

func (r *NV12Reference) rgb(yuv [3]float64) [3]float64 {
	rows := graphicsdriver.YUVToRGBRows(r.Matrix, r.Range)
	var c [3]float64
	for k := range c {
		v := float64(rows[4*k])*yuv[0] + float64(rows[4*k+1])*yuv[1] + float64(rows[4*k+2])*yuv[2] + float64(rows[4*k+3])
		c[k] = math.Min(math.Max(v, 0), 1)
	}
	return c
}

func (r *NV12Reference) inside(px, py float64) float64 {
	if px >= float64(r.Region.Min.X) && px < float64(r.Region.Max.X) && py >= float64(r.Region.Min.Y) && py < float64(r.Region.Max.Y) {
		return 1
	}
	return 0
}

// repeat is adjust_src_pos_for_address_repeat, for one axis.
func repeat(p, origin, size float64) float64 {
	d := p - origin
	upper := math.Max(origin, origin+size-1)
	v := d - size*math.Floor(d/size) + origin
	if v >= origin+size || v < origin {
		v = upper
	}
	return v
}

// At returns the premultiplied RGBA, in [0, 1], of a fragment at the position (sx, sy) of the
// source, in its pixels.
func (r *NV12Reference) At(sx, sy float64) [4]float64 {
	wrap := func(px, py float64) (float64, float64) {
		if r.Address != builtinshader.AddressRepeat {
			return px, py
		}
		return repeat(px, float64(r.Region.Min.X), float64(r.Region.Dx())), repeat(py, float64(r.Region.Min.Y), float64(r.Region.Dy()))
	}
	opaque := func(c [3]float64) [4]float64 { return [4]float64{c[0], c[1], c[2], 1} }

	if r.Filter == builtinshader.FilterNearest {
		if r.Address == builtinshader.AddressClampToZero && r.inside(sx, sy) == 0 {
			return [4]float64{}
		}
		return opaque(r.rgb(r.tap(wrap(math.Floor(sx)+0.5, math.Floor(sy)+0.5))))
	}

	// The taps are the centers of the texel of p1 and of the one before it, and the rate is how
	// far p1 is into its texel.
	fract := func(v float64) float64 { return v - math.Floor(v) }
	var c0, c1, rate [2]float64
	for k, s := range [2]float64{sx, sy} {
		var p1 float64
		if r.Filter == builtinshader.FilterLinear {
			p1 = s + 0.5
			rate[k] = fract(p1)
		} else {
			inversed := math.Min(1/r.Scale[k], 1)
			p1 = s + inversed/2
			rate[k] = math.Min(math.Max(fract(p1)/inversed, 0), 1)
		}
		c1[k] = math.Floor(p1) + 0.5
		c0[k] = c1[k] - 1
	}
	pos := [4][2]float64{{c0[0], c0[1]}, {c1[0], c0[1]}, {c0[0], c1[1]}, {c1[0], c1[1]}}
	weights := [4]float64{(1 - rate[0]) * (1 - rate[1]), rate[0] * (1 - rate[1]), (1 - rate[0]) * rate[1], rate[0] * rate[1]}

	var yuv [3]float64
	var a float64
	for k, p := range pos {
		px, py := wrap(p[0], p[1])
		w := weights[k]
		if r.Address == builtinshader.AddressClampToZero {
			w *= r.inside(px, py)
		}
		t := r.tap(px, py)
		for c := range yuv {
			yuv[c] += w * t[c]
		}
		a += w
	}
	if r.Address != builtinshader.AddressClampToZero {
		return opaque(r.rgb(yuv))
	}
	if a <= 0 {
		return [4]float64{}
	}
	for c := range yuv {
		yuv[c] /= a
	}
	coverage := math.Min(a, 1)
	c := r.rgb(yuv)
	return [4]float64{c[0] * coverage, c[1] * coverage, c[2] * coverage, coverage}
}

// At8 is At as the bytes of a pixel.
func (r *NV12Reference) At8(sx, sy float64) [4]byte {
	c := r.At(sx, sy)
	var b [4]byte
	for k := range b {
		b[k] = byte(math.Round(c[k] * 255))
	}
	return b
}

// NV12TestDriver wraps the driver of the platform with imports of NV12 frames whose planes are
// textures of that driver: RGBA ones, the Y plane in their red channel and the chroma plane in
// their red and green ones, which is where a shader reads an R8 and an RG8 texture. The NV12
// shaders then draw them as they would the planes of a surface, and what they draw can be read.
//
// The planes are images of their own, as those of a driver are: they cannot be read or written,
// each is disposed by itself, and the frame is released, once, after both are and the GPU is
// done with them (see SetBusy).
type NV12TestDriver struct {
	graphicsdriver.Graphics

	mu      sync.Mutex
	busy    bool
	next    uintptr
	frames  map[uintptr]*nv12Backing
	done    []func()
	retired chan func()
	faults  []string

	planeDisposals atomic.Int64
	releases       atomic.Int64
	planeReads     atomic.Int64
	nv12Draws      atomic.Int64
}

// nv12Backing is an imported frame: what its two planes share.
type nv12Backing struct {
	d         *NV12TestDriver
	frame     *NV12TestFrame
	y, uv     graphicsdriver.Image // the textures of the platform's driver
	imported  bool
	planeRefs int
	onRelease func()
}

type nv12Plane struct {
	graphicsdriver.Image
	b        *nv12Backing
	chroma   bool
	disposed bool
}

func (p *nv12Plane) Dispose() {
	p.Image.Dispose()

	d := p.b.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if p.disposed {
		d.faults = append(d.faults, "a plane was disposed twice")
		return
	}
	p.disposed = true
	d.planeDisposals.Add(1)
	p.b.planeRefs--
	if p.b.planeRefs == 0 {
		d.done = append(d.done, p.b.onRelease)
	}
}

func (p *nv12Plane) ReadPixels([]graphicsdriver.PixelsArgs) error {
	p.b.d.planeReads.Add(1)
	return fmt.Errorf("render: a plane of an NV12 image cannot be read: %w", errors.ErrUnsupported)
}

func (p *nv12Plane) WritePixels([]graphicsdriver.PixelsArgs) error {
	p.b.d.fault("a plane was written to")
	return errors.New("render: a plane of an NV12 image is read-only")
}

func (d *NV12TestDriver) fault(what string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.faults = append(d.faults, what)
}

// DrawTriangles gives the draw to the platform's driver, with the textures of the planes in
// their place. A draw from an NV12 image is one from both planes of one frame: Y, then chroma.
func (d *NV12TestDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	if _, ok := dst.(*nv12Plane); ok {
		d.fault("a plane was drawn to")
		return errors.New("render: a plane of an NV12 image cannot be drawn to")
	}
	var planes [graphics.ShaderSrcImageCount]*nv12Plane
	var n int
	for k, src := range srcs {
		if p, ok := src.(*nv12Plane); ok {
			planes[k] = p
			srcs[k] = p.Image
			n++
		}
	}
	if n > 0 {
		y, uv := planes[0], planes[1]
		switch {
		case n != 2 || y == nil || uv == nil:
			d.fault(fmt.Sprintf("a draw had %d planes, not Y and chroma as its first two sources", n))
		case y.chroma || !uv.chroma:
			d.fault("a draw had the planes in the wrong order")
		case y.b != uv.b:
			d.fault("a draw had the planes of two frames")
		case y.disposed || uv.disposed:
			d.fault("a draw had a disposed plane")
		}
		d.nv12Draws.Add(1)
	}
	return d.Graphics.DrawTriangles(dst, srcs, shader, dstRegions, indexOffset, blend, renderState, uniforms, versions)
}

func (d *NV12TestDriver) importFrame(handle uintptr, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b := d.frames[handle]
	if b == nil || b.imported {
		return graphicsdriver.ExternalImageResult{}, fmt.Errorf("render: no frame to import at handle %d", handle)
	}
	b.imported = true
	b.planeRefs = 2
	b.onRelease = onRelease
	uvW, uvH := b.frame.UVSize()
	return graphicsdriver.ExternalImageResult{
		Image:     &nv12Plane{Image: b.y, b: b},
		UVImage:   &nv12Plane{Image: b.uv, b: b, chroma: true},
		Width:     b.frame.Width,
		Height:    b.frame.Height,
		UVWidth:   uvW,
		UVHeight:  uvH,
		YUVMatrix: b.frame.Matrix,
		YUVRange:  b.frame.Range,
	}, nil
}

var (
	_ graphicsdriver.IOSurfaceImporter  = (*NV12TestDriver)(nil)
	_ graphicsdriver.D3DTextureImporter = (*NV12TestDriver)(nil)
	_ graphicsdriver.DMABufImporter     = (*NV12TestDriver)(nil)
)

func (d *NV12TestDriver) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	return graphicsdriver.IOSurfaceInfo{
		Available:      true,
		PixelFormats:   []uint32{graphicsdriver.IOSurfacePixelFormatNV12Limited, graphicsdriver.IOSurfacePixelFormatNV12Full},
		SupportsOpaque: true,
		MaxImageSize:   d.MaxImageSize(),
	}
}

func (d *NV12TestDriver) NewExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateIOSurfaceDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return d.importFrame(desc.Surface, onRelease)
}

func (d *NV12TestDriver) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	return graphicsdriver.D3DExternalInfo{
		Available:    true,
		D3DVersion:   12,
		DXGIFormats:  []uint32{graphicsdriver.DXGIFormatNV12},
		MaxImageSize: d.MaxImageSize(),
	}
}

func (d *NV12TestDriver) NewExternalD3DTextureImage(desc graphicsdriver.D3DSharedTextureDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if err := graphicsdriver.ValidateD3DSharedTextureDesc(desc); err != nil {
		return graphicsdriver.ExternalImageResult{}, err
	}
	return d.importFrame(desc.Handle, onRelease)
}

func (d *NV12TestDriver) QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	return graphicsdriver.VulkanDRMInfo{
		Available: true,
		Formats:   []uint32{graphicsdriver.DRMFormatNV12},
		Modifiers: map[uint32][]uint64{graphicsdriver.DRMFormatNV12: {0}},
	}
}

// NewExternalDMABufImage imports the frame whose handle is the descriptor of the first plane.
func (d *NV12TestDriver) NewExternalDMABufImage(desc graphicsdriver.DMABufDesc, onRelease func()) (graphicsdriver.ExternalImageResult, error) {
	if len(desc.Planes) == 0 {
		return graphicsdriver.ExternalImageResult{}, errors.New("render: no plane")
	}
	return d.importFrame(uintptr(desc.Planes[0].FD), onRelease)
}

// PollExternalReleases releases the frames whose planes are both disposed, unless the GPU is
// busy: the callbacks run one by one on a goroutine of their own.
func (d *NV12TestDriver) PollExternalReleases() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy {
		return nil
	}
	for _, f := range d.done {
		d.retired <- f
	}
	d.done = nil
	return nil
}

func (d *NV12TestDriver) SubmitWouldWait() bool { return false }

// SetBusy tells whether the GPU still uses what was disposed: nothing is released while it does.
func (d *NV12TestDriver) SetBusy(busy bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.busy = busy
}

// PlaneDisposals returns how many planes were disposed, Releases how many frames were released,
// PlaneReads how many reads of a plane were tried, and Draws how many draws had planes as sources.
func (d *NV12TestDriver) PlaneDisposals() int { return int(d.planeDisposals.Load()) }
func (d *NV12TestDriver) Releases() int       { return int(d.releases.Load()) }
func (d *NV12TestDriver) PlaneReads() int     { return int(d.planeReads.Load()) }
func (d *NV12TestDriver) Draws() int          { return int(d.nv12Draws.Load()) }

// AddFrame makes the textures of f, inside a frame, and returns the handle to import it with,
// once: the Surface of an IOSurfaceDesc, the Handle of a D3DSharedTextureDesc, or the FD of the
// first plane of a DMABufDesc.
//
// The textures are larger than the planes, and what is around a plane is not what is in it: a
// shader that reads past the edge of a plane draws a color that is not the frame's.
func (d *NV12TestDriver) AddFrame(t *testing.T, f *NV12TestFrame) uintptr {
	t.Helper()
	b := &nv12Backing{d: d, frame: f}
	uvW, uvH := f.UVSize()
	err := DrawExternally(nil, func(graphicsdriver.Graphics, *atlas.ExternalTarget) error {
		newPlane := func(w, h int, texel func(x, y int) [4]byte, poison [4]byte) (graphicsdriver.Image, error) {
			// A whole number of the grain of a texture's size and one more, so that the size is
			// that of the texture for any driver and there is something around the plane.
			tw, th := graphics.InternalImageSize(w+1), graphics.InternalImageSize(h+1)
			img, err := d.Graphics.NewImage(tw, th, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				return nil, err
			}
			pix := make([]byte, 4*tw*th)
			for y := range th {
				for x := range tw {
					c := poison
					if x < w && y < h {
						c = texel(x, y)
					}
					copy(pix[4*(y*tw+x):], c[:])
				}
			}
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, tw, th)}}); err != nil {
				img.Dispose()
				return nil, err
			}
			return img, nil
		}
		var err error
		// What is around the planes is far from any sample of a frame.
		b.y, err = newPlane(f.Width, f.Height, func(x, y int) [4]byte {
			return [4]byte{f.y[y*f.Width+x], 0x55, 0xaa, 0x33}
		}, [4]byte{0xff, 0xff, 0xff, 0xff})
		if err != nil {
			return err
		}
		b.uv, err = newPlane(uvW, uvH, func(x, y int) [4]byte {
			return [4]byte{f.uv[2*(y*uvW+x)], f.uv[2*(y*uvW+x)+1], 0x77, 0x11}
		}, [4]byte{0xff, 0x00, 0xff, 0xff})
		if err != nil {
			b.y.Dispose()
		}
		return err
	})
	if err != nil {
		t.Fatalf("making the textures of an NV12 frame: %v", err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	d.frames[d.next] = b
	return d.next
}

// CheckFaults fails the test if the driver was used as no driver of NV12 images may be.
func (d *NV12TestDriver) CheckFaults(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.faults {
		t.Errorf("NV12 driver: %s", f)
	}
	d.faults = nil
}

// InFrameForTesting reports whether a frame is open.
func InFrameForTesting() bool {
	return inFrame.Load()
}

// UseNV12TestDriver puts an NV12TestDriver in place of the driver, inside a frame, until the test
// ends. With singleThread, the renderer runs its commands on the goroutine that calls it.
func UseNV12TestDriver(t *testing.T, singleThread bool) *NV12TestDriver {
	t.Helper()
	if singleThread && GraphicsLibrary(library.Load()) == GraphicsLibraryOpenGL {
		// The textures of the planes are those of the platform's driver, and OpenGL draws on the
		// thread of its context alone, which is not the one a test runs on. NV12 images with one
		// thread are tested with a driver that draws nothing as well, in package host.
		t.Skip("the OpenGL driver draws on the thread of its context alone")
	}
	if inFrame.Load() {
		if err := EndFrame(); err != nil {
			t.Fatal(err)
		}
	}
	if err := Flush(false); err != nil {
		t.Fatal(err)
	}

	lifecycleM.Lock()
	realDriver, realSingleThread := driver, options.SingleThread
	d := &NV12TestDriver{
		Graphics: realDriver,
		frames:   map[uintptr]*nv12Backing{},
		retired:  make(chan func(), 1024),
	}
	storeDriverLocked(d)
	options.SingleThread = singleThread
	isSingleThread.Store(singleThread)
	lifecycleM.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for f := range d.retired {
			d.releases.Add(1)
			if f != nil {
				f()
			}
		}
	}()
	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		d.SetBusy(false)
		if inFrame.Load() {
			if err := EndFrame(); err != nil {
				t.Errorf("EndFrame: %v", err)
			}
		}
		if err := Flush(false); err != nil {
			t.Errorf("Flush: %v", err)
		}
		waitFor(t, "every NV12 image to be released", func() bool {
			pending, err := PollExternalReleases()
			if err != nil {
				t.Errorf("PollExternalReleases: %v", err)
			}
			return pending == 0 && !releaserRunning()
		})
		d.CheckFaults(t)

		// The textures of the frames that were never imported.
		d.mu.Lock()
		var unused []graphicsdriver.Image
		for _, b := range d.frames {
			if !b.imported {
				unused = append(unused, b.y, b.uv)
			}
		}
		d.mu.Unlock()
		if err := BeginFrame(); err != nil {
			t.Errorf("BeginFrame: %v", err)
		}
		if len(unused) > 0 {
			if err := DrawExternally(nil, func(graphicsdriver.Graphics, *atlas.ExternalTarget) error {
				for _, img := range unused {
					img.Dispose()
				}
				return nil
			}); err != nil {
				t.Errorf("disposing the frames that were not imported: %v", err)
			}
		}
		if err := EndFrame(); err != nil {
			t.Errorf("EndFrame: %v", err)
		}
		if err := Flush(false); err != nil {
			t.Errorf("Flush: %v", err)
		}

		lifecycleM.Lock()
		storeDriverLocked(realDriver)
		options.SingleThread = realSingleThread
		isSingleThread.Store(realSingleThread)
		lifecycleM.Unlock()
		close(d.retired)
		<-done
		if err := BeginFrame(); err != nil {
			t.Errorf("BeginFrame: %v", err)
		}
	})
	return d
}
