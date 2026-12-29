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

package atlas_test

import (
	"bytes"
	"errors"
	"image"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

func TestDrawExternallyFlushesBufferedWritePixels(t *testing.T) {
	const w, h = 4, 4
	g := render.GraphicsDriver()
	dst := atlas.NewImage(w, h, atlas.ImageTypeUnmanaged)
	defer dst.Deallocate()

	// Buffer a CPU pixel write on dst, then immediately draw externally to dst.
	// RunExternal must flush buffered writes ahead of the external callback so
	// stale CPU pixels cannot overwrite the external render on a later read.
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, w*h)
	green := bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, w*h)

	dst.WritePixels(render.GraphicsDriver(), red, image.Rect(0, 0, w, h))
	if err := atlas.DrawExternally(g, dst, func(_ graphicsdriver.Graphics, target *atlas.ExternalTarget) error {
		if target == nil || target.Image == nil {
			t.Fatalf("expected non-nil ExternalTarget and Image")
		}
		region := image.Rect(target.Origin.X, target.Origin.Y, target.Origin.X+w, target.Origin.Y+h)
		return target.Image.WritePixels([]graphicsdriver.PixelsArgs{{
			Pixels: green,
			Region: region,
		}})
	}); err != nil {
		t.Fatalf("DrawExternally: %v", err)
	}

	got := make([]byte, w*h*4)
	ok, err := dst.ReadPixels(g, got, image.Rect(0, 0, w, h))
	if err != nil {
		t.Fatalf("ReadPixels: %v", err)
	}
	if !ok {
		t.Fatalf("ReadPixels returned ok=false, want true")
	}
	if !bytes.Equal(got, green) {
		t.Fatalf("pixels after DrawExternally = %x, want %x (stale buffered WritePixels overwrote external draw)", got[:16], green[:16])
	}
}

func TestDrawExternallyNilTargetAndNonUnmanagedError(t *testing.T) {
	g := render.GraphicsDriver()

	var gotNilTarget bool
	if err := atlas.DrawExternally(g, nil, func(_ graphicsdriver.Graphics, target *atlas.ExternalTarget) error {
		gotNilTarget = target == nil
		return nil
	}); err != nil {
		t.Fatalf("DrawExternally(nil): %v", err)
	}
	if !gotNilTarget {
		t.Errorf("DrawExternally(nil) did not pass nil ExternalTarget")
	}

	reg := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
	defer reg.Deallocate()

	var called bool
	if err := atlas.DrawExternally(g, reg, func(_ graphicsdriver.Graphics, _ *atlas.ExternalTarget) error {
		called = true
		return nil
	}); err == nil {
		t.Errorf("DrawExternally on regular image succeeded, want error")
	}
	if called {
		t.Errorf("DrawExternally callback ran for non-unmanaged image")
	}
}

// There is one NV12 shader for each filter and address, made once.
func TestNV12ShaderIsCached(t *testing.T) {
	seen := map[*atlas.Shader][2]int{}
	for filter := builtinshader.Filter(0); filter < builtinshader.FilterCount; filter++ {
		for address := builtinshader.Address(0); address < builtinshader.AddressCount; address++ {
			s := atlas.NV12Shader(filter, address)
			if s == nil {
				t.Fatalf("NV12Shader(%d, %d) = nil", filter, address)
			}
			if other, ok := seen[s]; ok {
				t.Errorf("NV12Shader(%d, %d) is the shader of (%d, %d)", filter, address, other[0], other[1])
			}
			seen[s] = [2]int{int(filter), int(address)}

			// From any goroutine, the same one.
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if again := atlas.NV12Shader(filter, address); again != s {
						t.Errorf("NV12Shader(%d, %d) gave another shader the second time", filter, address)
					}
				})
			}
			wg.Wait()
		}
	}
	if len(seen) != 9 {
		t.Errorf("%d NV12 shaders, want 9", len(seen))
	}
}

// nv12Planes is what a driver holds of an imported NV12 frame: two images, and the release of the
// frame after both are disposed.
type nv12Planes struct {
	mu        sync.Mutex
	refs      int
	disposals [2]int
	onRelease func()
}

type nv12PlaneImage struct {
	p     *nv12Planes
	index int
}

func (i *nv12PlaneImage) Dispose() {
	i.p.mu.Lock()
	i.p.disposals[i.index]++
	i.p.refs--
	release := i.p.refs == 0
	i.p.mu.Unlock()
	if release {
		// As a driver does: off the render thread.
		go i.p.onRelease()
	}
}
func (i *nv12PlaneImage) ReadPixels([]graphicsdriver.PixelsArgs) error  { return errors.ErrUnsupported }
func (i *nv12PlaneImage) WritePixels([]graphicsdriver.PixelsArgs) error { return errors.ErrUnsupported }
func (i *nv12PlaneImage) ClearDepth(float32, image.Rectangle) error     { return nil }

func (p *nv12Planes) counts() (y, uv int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.disposals[0], p.disposals[1]
}

func importNV12Planes(t *testing.T, p *nv12Planes, w, h int, m graphicsdriver.YUVMatrix, r graphicsdriver.YUVRange, onRelease, onDeallocate func()) *atlas.Image {
	t.Helper()
	img, err := atlas.NewExternalImage(render.GraphicsDriver(), func(release func()) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
		return graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			p.refs = 2
			p.onRelease = release
			return graphicsdriver.ExternalImageResult{
				Image:     &nv12PlaneImage{p: p, index: 0},
				UVImage:   &nv12PlaneImage{p: p, index: 1},
				Width:     w,
				Height:    h,
				UVWidth:   (w + 1) / 2,
				UVHeight:  (h + 1) / 2,
				YUVMatrix: m,
				YUVRange:  r,
			}, nil
		}, "test")
	}, onRelease, onDeallocate)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func flushAtlasCommands(t *testing.T) {
	t.Helper()
	if err := graphicscommand.FlushCommands(render.GraphicsDriver(), graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	graphicscommand.Sync()
	if err := graphicscommand.DrainAsyncErr(); err != nil {
		t.Fatal(err)
	}
}

// An NV12 image is one image that owns both of its planes: there is no image of the chroma plane
// to deallocate, to collect or to forget. Deallocating it disposes both, and the frame is
// released once.
func TestNV12ImageOwnsBothPlanes(t *testing.T) {
	backends := atlas.BackendCountForTesting()

	p := &nv12Planes{}
	var released, deallocated atomic.Int64
	img := importNV12Planes(t, p, 17, 9, graphicsdriver.YUVMatrixBT601, graphicsdriver.YUVRangeDefault, func() { released.Add(1) }, func() { deallocated.Add(1) })

	if !img.IsNV12() {
		t.Error("IsNV12() = false")
	}
	if w, h := img.Size(); w != 17 || h != 9 {
		t.Errorf("Size() = %d, %d, want 17, 9", w, h)
	}
	// Half the size, rounded up.
	if w, h := img.UVSize(); w != 9 || h != 5 {
		t.Errorf("UVSize() = %d, %d, want 9, 5", w, h)
	}
	// What the driver did not tell is resolved: the image has no default.
	if m, r := img.YUVMeta(); m != graphicsdriver.YUVMatrixBT601 || r != graphicsdriver.YUVRangeLimited {
		t.Errorf("YUVMeta() = %d, %d, want BT.601, limited", m, r)
	}
	// Each plane is a texture of its own, and none is on an atlas.
	if got := atlas.BackendCountForTesting(); got != backends+2 {
		t.Errorf("%d backends after the import, want %d: one for each plane", got, backends+2)
	}
	if img.IsOnAtlasForTesting() {
		t.Error("an NV12 image is on an atlas")
	}

	img.Deallocate()
	// Twice is once.
	img.Deallocate()
	if got := atlas.BackendCountForTesting(); got != backends {
		t.Errorf("%d backends after Deallocate, want %d: both planes are gone", got, backends)
	}
	if n := deallocated.Load(); n != 1 {
		t.Errorf("onDeallocate was called %d times, want 1", n)
	}
	flushAtlasCommands(t)
	if y, uv := p.counts(); y != 1 || uv != 1 {
		t.Errorf("Y was disposed %d times and chroma %d times, want once each", y, uv)
	}
	waitUntil(t, "onRelease", func() bool { return released.Load() == 1 })
	time.Sleep(10 * time.Millisecond)
	if n := released.Load(); n != 1 {
		t.Errorf("onRelease was called %d times, want 1", n)
	}

	// The metadata of a deallocated image is still its own.
	if !img.IsNV12() {
		t.Error("IsNV12() of a deallocated image = false")
	}
	if w, h := img.UVSize(); w != 9 || h != 5 {
		t.Errorf("UVSize() of a deallocated image = %d, %d, want 9, 5", w, h)
	}
}

// An NV12 image that is collected without being deallocated has both planes disposed, by the one
// cleanup of the image.
func TestNV12ImageIsCleanedUpWhenCollected(t *testing.T) {
	backends := atlas.BackendCountForTesting()
	p := &nv12Planes{}
	var released, deallocated atomic.Int64
	func() {
		importNV12Planes(t, p, 8, 8, 0, 0, func() { released.Add(1) }, func() { deallocated.Add(1) })
	}()
	waitUntil(t, "the cleanup of the collected image", func() bool {
		runtime.GC()
		return deallocated.Load() == 1
	})
	// The cleanup deallocates in the frame, or defers it to where a frame flushes it.
	waitUntil(t, "both planes to be disposed", func() bool {
		atlas.FlushDeferredForTesting()
		flushAtlasCommands(t)
		y, uv := p.counts()
		return y == 1 && uv == 1
	})
	waitUntil(t, "onRelease", func() bool { return released.Load() == 1 })
	if got := atlas.BackendCountForTesting(); got != backends {
		t.Errorf("%d backends after the cleanup, want %d", got, backends)
	}
	if n := deallocated.Load(); n != 1 {
		t.Errorf("onDeallocate was called %d times, want 1", n)
	}
}

// Without an onRelease of the caller's, the planes are disposed all the same.
func TestNV12ImageWithoutOnRelease(t *testing.T) {
	p := &nv12Planes{}
	img := importNV12Planes(t, p, 4, 2, 0, 0, nil, nil)
	if m, r := img.YUVMeta(); m != graphicsdriver.YUVMatrixBT709 || r != graphicsdriver.YUVRangeLimited {
		t.Errorf("YUVMeta() = %d, %d, want BT.709, limited", m, r)
	}
	img.Deallocate()
	flushAtlasCommands(t)
	if y, uv := p.counts(); y != 1 || uv != 1 {
		t.Errorf("Y was disposed %d times and chroma %d times, want once each", y, uv)
	}
}

// An image that is not NV12 is as it was: one plane, and none of the metadata.
func TestExternalImageOfOnePlaneIsNotNV12(t *testing.T) {
	backends := atlas.BackendCountForTesting()
	p := &nv12Planes{}
	img, err := atlas.NewExternalImage(render.GraphicsDriver(), func(release func()) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
		return graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			p.refs = 1
			p.onRelease = release
			return graphicsdriver.ExternalImageResult{Image: &nv12PlaneImage{p: p}, Width: 6, Height: 4}, nil
		}, "test")
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if img.IsNV12() {
		t.Error("an image of one plane is NV12")
	}
	if w, h := img.UVSize(); w != 0 || h != 0 {
		t.Errorf("UVSize() = %d, %d, want 0, 0", w, h)
	}
	if m, r := img.YUVMeta(); m != graphicsdriver.YUVMatrixDefault || r != graphicsdriver.YUVRangeDefault {
		t.Errorf("YUVMeta() = %d, %d, want the defaults", m, r)
	}
	if got := atlas.BackendCountForTesting(); got != backends+1 {
		t.Errorf("%d backends after the import, want %d", got, backends+1)
	}
	img.Deallocate()
	if got := atlas.BackendCountForTesting(); got != backends {
		t.Errorf("%d backends after Deallocate, want %d", got, backends)
	}
	flushAtlasCommands(t)
	if y, _ := p.counts(); y != 1 {
		t.Errorf("the image was disposed %d times, want 1", y)
	}
}

// ReadPixelsNV12 is for an NV12 image, and for a region of it.
func TestReadPixelsNV12Guards(t *testing.T) {
	p := &nv12Planes{}
	img := importNV12Planes(t, p, 8, 6, 0, 0, nil, nil)
	defer img.Deallocate()
	rgba := atlas.NewImage(8, 6, atlas.ImageTypeUnmanaged)
	defer rgba.Deallocate()

	u := graphicsdriver.NV12Uniforms(graphicsdriver.YUVMatrixBT709, graphicsdriver.YUVRangeLimited, image.Rect(0, 0, 8, 6), 4, 3)
	for name, op := range map[string]func(){
		"an RGBA image": func() {
			_ = rgba.ReadPixelsNV12(render.GraphicsDriver(), make([]byte, 4*8*6), image.Rect(0, 0, 8, 6), u)
		},
		"a wrong length": func() {
			_ = img.ReadPixelsNV12(render.GraphicsDriver(), make([]byte, 4*8*6-1), image.Rect(0, 0, 8, 6), u)
		},
		"a region outside the image": func() {
			_ = img.ReadPixelsNV12(render.GraphicsDriver(), make([]byte, 4*8*6), image.Rect(1, 1, 9, 7), u)
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("ReadPixelsNV12 of %s did not panic", name)
				}
			}()
			op()
		}()
	}
	// An empty region reads nothing, and draws nothing.
	if err := img.ReadPixelsNV12(render.GraphicsDriver(), nil, image.Rectangle{}, u); err != nil {
		t.Errorf("ReadPixelsNV12 of an empty region: %v", err)
	}
}
