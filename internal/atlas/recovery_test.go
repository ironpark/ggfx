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
	"errors"
	"image"
	"image/color"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
	etesting "github.com/ironpark/ggfx/internal/testing"
)

var errRejected = errors.New("rejected by the test driver")

// rejectingDriver is the test's driver, rejecting the creations the test tells it to.
type rejectingDriver struct {
	graphicsdriver.Graphics

	rejectImages atomic.Bool
	rejectShader atomic.Pointer[graphicsdriver.ShaderDescriptor]
}

func (d *rejectingDriver) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	if d.rejectImages.Load() {
		return nil, errRejected
	}
	return d.Graphics.NewImage(width, height, format)
}

func (d *rejectingDriver) NewShader(desc *graphicsdriver.ShaderDescriptor) (graphicsdriver.Shader, error) {
	if desc == d.rejectShader.Load() {
		return nil, errRejected
	}
	return d.Graphics.NewShader(desc)
}

func readPixel(t *testing.T, img *atlas.Image, g graphicsdriver.Graphics) (color.RGBA, error) {
	t.Helper()
	pix := make([]byte, 4)
	ok, err := img.ReadPixels(g, pix, image.Rect(0, 0, 1, 1))
	if err == nil && !ok {
		t.Fatal("ReadPixels failed without an error")
	}
	return color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: pix[3]}, err
}

// A shader whose creation the driver rejected is made anew at its next use, as the built-in
// shaders shared by every image are: a transient rejection does not stick to the program.
func TestShaderRecreatedAfterRejectedCreation(t *testing.T) {
	g := render.GraphicsDriver()
	d := &rejectingDriver{Graphics: g}

	const w, h = 1, 1
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	dst.WritePixels(g, []byte{0, 0, 0, 0xff}, image.Rect(0, 0, w, h))
	if _, err := readPixel(t, dst, g); err != nil {
		t.Fatal(err)
	}

	s := atlas.NewShader(etesting.ShaderProgramFill(0x40, 0x80, 0xc0, 0xff), "")
	d.rejectShader.Store(s.Program().Descriptor())
	draw := func() {
		dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{}, quadVertices(w, h, 0, 0, 1), graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, image.Rect(0, 0, w, h), [graphics.ShaderSrcImageCount]image.Rectangle{}, s, nil)
	}

	draw()
	got, err := readPixel(t, dst, d)
	if !errors.Is(err, errRejected) {
		t.Fatalf("flush with the rejected shader: err = %v, want %v", err, errRejected)
	}
	if !errors.Is(err, graphicscommand.ErrInvalidProxyState) {
		t.Errorf("flush with the rejected shader: err = %v, want the draw reported skipped too", err)
	}
	// The draw with the rejected shader is skipped; the image keeps its pixels and stays valid.
	if want := (color.RGBA{A: 0xff}); got != want {
		t.Errorf("pixel after the skipped draw = %v, want %v", got, want)
	}
	if dst.IsInvalidated() {
		t.Error("destination of a skipped plain draw is invalidated")
	}

	d.rejectShader.Store(nil)
	draw()
	got, err = readPixel(t, dst, g)
	if err != nil {
		t.Fatalf("flush after the rejection: %v", err)
	}
	if want := (color.RGBA{R: 0x40, G: 0x80, B: 0xc0, A: 0xff}); got != want {
		t.Errorf("pixel drawn with the recreated shader = %v, want %v", got, want)
	}
}

// A page whose texture failed takes no new image: a new one goes to a fresh page. The images on
// the failed page report it and error on access instead of drawing blank, and leave with it.
func TestFailedPageTakesNoImages(t *testing.T) {
	g := render.GraphicsDriver()
	d := &rejectingDriver{Graphics: g}

	// Start from an empty queue, so that only the page below is created in the rejecting flush.
	flushed := atlas.NewImage(1, 1, atlas.ImageTypeRegular)
	flushed.WritePixels(g, []byte{0, 0, 0, 0}, image.Rect(0, 0, 1, 1))
	if _, err := readPixel(t, flushed, g); err != nil {
		t.Fatal(err)
	}

	lost := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	lost.AllocateOnNewSourcePageForTesting()
	d.rejectImages.Store(true)
	_, err := readPixel(t, lost, d)
	d.rejectImages.Store(false)
	if !errors.Is(err, errRejected) {
		t.Fatalf("flush creating the page: err = %v, want %v", err, errRejected)
	}
	if !lost.IsInvalidated() {
		t.Fatal("image on a page whose creation failed is not invalidated")
	}

	fresh := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	fresh.AllocateOnBackendsOfForTesting(lost)
	if fresh.SharesBackendForTesting(lost) {
		t.Fatal("a new image was put on a failed page")
	}
	fresh.WritePixels(g, make([]byte, 4*8*8), image.Rect(0, 0, 8, 8))
	if _, err := readPixel(t, fresh, g); err != nil {
		t.Fatalf("image on a fresh page: %v", err)
	}
	if fresh.IsInvalidated() {
		t.Error("image on a fresh page is invalidated")
	}

	// The lost image errors on access, rather than reading or drawing blank pixels.
	lost.WritePixels(g, make([]byte, 4*8*8), image.Rect(0, 0, 8, 8))
	if _, err := readPixel(t, lost, g); !errors.Is(err, graphicscommand.ErrInvalidProxyState) {
		t.Errorf("reading an image on a failed page: err = %v, want %v", err, graphicscommand.ErrInvalidProxyState)
	}

	// Deallocating it releases the failed page without any further error.
	lost.Deallocate()
	fresh.Deallocate()
	if _, err := readPixel(t, flushed, g); err != nil {
		t.Errorf("flush after deallocating the lost image: %v", err)
	}
}

// Unit test for B6: failed backends hold no GPU texture and must be excluded from
// TotalGPUImageMemoryUsageInBytes and ReadBackendStats.
func TestFailedPageExcludedFromMemoryAndStats(t *testing.T) {
	g := render.GraphicsDriver()
	d := &rejectingDriver{Graphics: g}

	flushed := atlas.NewImage(1, 1, atlas.ImageTypeRegular)
	defer flushed.Deallocate()
	flushed.WritePixels(g, []byte{0, 0, 0, 0}, image.Rect(0, 0, 1, 1))
	if _, err := readPixel(t, flushed, g); err != nil {
		t.Fatal(err)
	}

	beforeMem := atlas.TotalGPUImageMemoryUsageInBytes()
	beforeStats := len(atlas.ReadBackendStats(nil))

	lost := atlas.NewImage(16, 16, atlas.ImageTypeRegular)
	defer lost.Deallocate()
	lost.AllocateOnNewSourcePageForTesting()

	d.rejectImages.Store(true)
	_, err := readPixel(t, lost, d)
	d.rejectImages.Store(false)
	if !errors.Is(err, errRejected) {
		t.Fatalf("flush creating failed page: err = %v, want %v", err, errRejected)
	}
	if !lost.IsInvalidated() {
		t.Fatal("lost image is not invalidated")
	}

	if gotMem := atlas.TotalGPUImageMemoryUsageInBytes(); gotMem != beforeMem {
		t.Errorf("TotalGPUImageMemoryUsageInBytes() = %d, want %d (failed backend counted)", gotMem, beforeMem)
	}
	if gotStats := len(atlas.ReadBackendStats(nil)); gotStats != beforeStats {
		t.Errorf("len(ReadBackendStats) = %d, want %d (failed backend counted)", gotStats, beforeStats)
	}
}
