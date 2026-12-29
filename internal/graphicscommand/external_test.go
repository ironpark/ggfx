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

package graphicscommand_test

import (
	"errors"
	"image"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

// planeImage is an image of a driver that only counts how it is disposed.
type planeImage struct {
	disposals int
}

func (p *planeImage) Dispose()                                      { p.disposals++ }
func (p *planeImage) ReadPixels([]graphicsdriver.PixelsArgs) error  { return errors.ErrUnsupported }
func (p *planeImage) WritePixels([]graphicsdriver.PixelsArgs) error { return errors.ErrUnsupported }
func (p *planeImage) ClearDepth(float32, image.Rectangle) error     { return nil }

var _ graphicsdriver.Image = (*planeImage)(nil)

func flush(t *testing.T) {
	t.Helper()
	if err := graphicscommand.FlushCommands(render.GraphicsDriver(), graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	// The commands may run on the render thread, after FlushCommands returns.
	graphicscommand.Sync()
	if err := graphicscommand.DrainAsyncErr(); err != nil {
		t.Fatal(err)
	}
}

// An import of an NV12 image gives a proxy for each plane, of its own size, and the matrix and
// range the driver reports. Each proxy disposes its own plane, once.
func TestNewExternalImageNV12(t *testing.T) {
	y, uv := &planeImage{}, &planeImage{}
	yImg, uvImg, m, r, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
		return graphicsdriver.ExternalImageResult{
			Image: y, UVImage: uv,
			Width: 17, Height: 9, UVWidth: 9, UVHeight: 5,
			YUVMatrix: graphicsdriver.YUVMatrixBT601, YUVRange: graphicsdriver.YUVRangeFull,
		}, nil
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if yImg == nil || uvImg == nil || yImg == uvImg {
		t.Fatalf("the proxies are %p and %p, want two", yImg, uvImg)
	}
	if w, h := yImg.Size(); w != 17 || h != 9 {
		t.Errorf("the Y plane is %dx%d, want 17x9", w, h)
	}
	if w, h := uvImg.Size(); w != 9 || h != 5 {
		t.Errorf("the chroma plane is %dx%d, want 9x5", w, h)
	}
	// The size of an external image is that of its texture: it is not rounded up.
	if w, h := yImg.InternalSize(); w != 17 || h != 9 {
		t.Errorf("the internal size of the Y plane is %dx%d, want 17x9", w, h)
	}
	if w, h := uvImg.InternalSize(); w != 9 || h != 5 {
		t.Errorf("the internal size of the chroma plane is %dx%d, want 9x5", w, h)
	}
	if m != graphicsdriver.YUVMatrixBT601 || r != graphicsdriver.YUVRangeFull {
		t.Errorf("the matrix and range are %d, %d, want those of the driver", m, r)
	}

	uvImg.Dispose()
	flush(t)
	if y.disposals != 0 || uv.disposals != 1 {
		t.Fatalf("after the chroma proxy was disposed, Y was disposed %d times and chroma %d times, want 0 and 1", y.disposals, uv.disposals)
	}
	yImg.Dispose()
	flush(t)
	if y.disposals != 1 || uv.disposals != 1 {
		t.Fatalf("Y was disposed %d times and chroma %d times, want once each", y.disposals, uv.disposals)
	}
}

// An import of an image of one plane gives one proxy, and the defaults.
func TestNewExternalImageOnePlane(t *testing.T) {
	y := &planeImage{}
	yImg, uvImg, m, r, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
		// What a driver says of the colors of an image that is not NV12 is not used.
		return graphicsdriver.ExternalImageResult{Image: y, Width: 5, Height: 3, YUVMatrix: graphicsdriver.YUVMatrixBT601, YUVRange: graphicsdriver.YUVRangeFull}, nil
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if uvImg != nil {
		t.Error("an image of one plane has a chroma proxy")
	}
	if m != graphicsdriver.YUVMatrixDefault || r != graphicsdriver.YUVRangeDefault {
		t.Errorf("the matrix and range of an image of one plane are %d, %d, want the defaults", m, r)
	}
	if w, h := yImg.Size(); w != 5 || h != 3 {
		t.Errorf("the image is %dx%d, want 5x3", w, h)
	}
	yImg.Dispose()
	flush(t)
	if y.disposals != 1 {
		t.Errorf("the image was disposed %d times, want 1", y.disposals)
	}
}

// What an import gives that is not a valid image is disposed, both planes of it, at once: there
// is no proxy to dispose them later, and the driver releases the frame after both alone.
func TestNewExternalImageDisposesInvalidResults(t *testing.T) {
	importErr := errors.New("injected import failure")
	for _, c := range []struct {
		name    string
		result  func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error)
		want    string
		wantErr error
	}{
		{
			name: "no size",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, UVWidth: 2, UVHeight: 2}, nil
			},
			want: "invalid dimensions",
		},
		{
			name: "negative size",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: -4, Height: 4, UVWidth: 2, UVHeight: 2}, nil
			},
			want: "invalid dimensions",
		},
		{
			name: "chroma plane too small",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 5, Height: 3, UVWidth: 2, UVHeight: 1}, nil
			},
			want: "chroma plane",
		},
		{
			name: "chroma plane of the size of the image",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4, UVWidth: 4, UVHeight: 4}, nil
			},
			want: "chroma plane",
		},
		{
			name: "chroma plane without a size",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4}, nil
			},
			want: "chroma plane",
		},
		{
			name: "invalid matrix",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2, YUVMatrix: 9}, nil
			},
			want: "color metadata",
		},
		{
			name: "invalid range",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2, YUVRange: 9}, nil
			},
			want: "color metadata",
		},
		{
			name: "an error with images",
			result: func(y, uv *planeImage) (graphicsdriver.ExternalImageResult, error) {
				return graphicsdriver.ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2}, importErr
			},
			wantErr: importErr,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			y, uv := &planeImage{}, &planeImage{}
			yImg, uvImg, _, _, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
				return c.result(y, uv)
			}, "test")
			if err == nil || yImg != nil || uvImg != nil {
				t.Fatalf("NewExternalImage = %v, %v, %v, want an error and no image", yImg, uvImg, err)
			}
			if c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Errorf("the error is %v, want %v", err, c.wantErr)
			}
			if c.want != "" && !strings.Contains(err.Error(), c.want) {
				t.Errorf("the error is %q, want one about %q", err, c.want)
			}
			if y.disposals != 1 || uv.disposals != 1 {
				t.Errorf("Y was disposed %d times and chroma %d times, want once each", y.disposals, uv.disposals)
			}
		})
	}

	// One image given for both planes is one image: it is disposed exactly once.
	t.Run("one image for both planes", func(t *testing.T) {
		both := &planeImage{}
		_, _, _, _, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			return graphicsdriver.ExternalImageResult{Image: both, UVImage: both, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2}, nil
		}, "test")
		if err == nil || !strings.Contains(err.Error(), "one image for both planes") {
			t.Fatalf("the error is %v, want one about the planes being one image", err)
		}
		if both.disposals != 1 {
			t.Errorf("the image was disposed %d times, want 1", both.disposals)
		}
	})

	// Aliased handles returned alongside an error are also disposed once.
	t.Run("aliased partial result on error", func(t *testing.T) {
		both := &planeImage{}
		wantErr := errors.New("import failed")
		_, _, _, _, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			return graphicsdriver.ExternalImageResult{Image: both, UVImage: both, Width: 4, Height: 4}, wantErr
		}, "test")
		if !errors.Is(err, wantErr) {
			t.Fatalf("the error is %v, want %v", err, wantErr)
		}
		if both.disposals != 1 {
			t.Errorf("the aliased image was disposed %d times, want 1", both.disposals)
		}
	})

	// A chroma plane alone is no image, and is disposed.
	t.Run("chroma plane alone", func(t *testing.T) {
		uv := &planeImage{}
		_, _, _, _, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			return graphicsdriver.ExternalImageResult{UVImage: uv, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2}, nil
		}, "test")
		if err == nil {
			t.Fatal("an import of a chroma plane alone gave an image")
		}
		if uv.disposals != 1 {
			t.Errorf("the chroma plane was disposed %d times, want 1", uv.disposals)
		}
	})

	// An import that fails and gives nothing has nothing disposed.
	t.Run("an error alone", func(t *testing.T) {
		_, _, _, _, err := graphicscommand.NewExternalImage(func() (graphicsdriver.ExternalImageResult, error) {
			return graphicsdriver.ExternalImageResult{}, importErr
		}, "test")
		if !errors.Is(err, importErr) {
			t.Errorf("the error is %v, want %v", err, importErr)
		}
	})
}

// nv12Importer is a driver that imports NV12 images, which report what the test says of their
// colors.
type nv12Importer struct {
	graphicsdriver.Graphics
	y, uv  *planeImage
	found  graphicsdriver.YUVMatrix
	foundR graphicsdriver.YUVRange
}

func (d *nv12Importer) result() (graphicsdriver.ExternalImageResult, error) {
	return graphicsdriver.ExternalImageResult{
		Image: d.y, UVImage: d.uv, Width: 8, Height: 6, UVWidth: 4, UVHeight: 3,
		YUVMatrix: d.found, YUVRange: d.foundR,
	}, nil
}

func (d *nv12Importer) QueryIOSurfaceInfo() graphicsdriver.IOSurfaceInfo {
	return graphicsdriver.IOSurfaceInfo{Available: true}
}

func (d *nv12Importer) NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc, func()) (graphicsdriver.ExternalImageResult, error) {
	return d.result()
}

func (d *nv12Importer) QueryD3DExternalInfo() graphicsdriver.D3DExternalInfo {
	return graphicsdriver.D3DExternalInfo{Available: true}
}

func (d *nv12Importer) NewExternalD3DTextureImage(graphicsdriver.D3DSharedTextureDesc, func()) (graphicsdriver.ExternalImageResult, error) {
	return d.result()
}

func (d *nv12Importer) QueryVulkanDRMInfo() graphicsdriver.VulkanDRMInfo {
	return graphicsdriver.VulkanDRMInfo{Available: true}
}

func (d *nv12Importer) NewExternalDMABufImage(graphicsdriver.DMABufDesc, func()) (graphicsdriver.ExternalImageResult, error) {
	return d.result()
}

var (
	_ graphicsdriver.IOSurfaceImporter  = (*nv12Importer)(nil)
	_ graphicsdriver.D3DTextureImporter = (*nv12Importer)(nil)
	_ graphicsdriver.DMABufImporter     = (*nv12Importer)(nil)
)

// The matrix and the range of an imported NV12 image are what was asked for, or else what the
// driver found, or else BT.709 and the limited range: never a default.
func TestNewExternalImagesResolveYUVOptions(t *testing.T) {
	const (
		bt601   = graphicsdriver.YUVMatrixBT601
		bt709   = graphicsdriver.YUVMatrixBT709
		bt2020  = graphicsdriver.YUVMatrixBT2020
		limited = graphicsdriver.YUVRangeLimited
		full    = graphicsdriver.YUVRangeFull
	)
	for _, c := range []struct {
		name         string
		reqM, foundM graphicsdriver.YUVMatrix
		reqR, foundR graphicsdriver.YUVRange
		wantM        graphicsdriver.YUVMatrix
		wantR        graphicsdriver.YUVRange
	}{
		{name: "nothing", wantM: bt709, wantR: limited},
		{name: "found", foundM: bt601, foundR: full, wantM: bt601, wantR: full},
		{name: "asked", reqM: bt2020, reqR: full, wantM: bt2020, wantR: full},
		{name: "asked over found", reqM: bt2020, reqR: limited, foundM: bt601, foundR: full, wantM: bt2020, wantR: limited},
		{name: "matrix asked, range found", reqM: bt601, foundM: bt2020, foundR: full, wantM: bt601, wantR: full},
	} {
		t.Run(c.name, func(t *testing.T) {
			imports := map[string]func(d *nv12Importer) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error){
				"IOSurface": func(d *nv12Importer) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
					return graphicscommand.NewExternalIOSurfaceImage(d, graphicsdriver.IOSurfaceDesc{Surface: 1, YUVMatrix: c.reqM, YUVRange: c.reqR}, nil)
				},
				"D3D": func(d *nv12Importer) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
					return graphicscommand.NewExternalD3DTextureImage(d, graphicsdriver.D3DSharedTextureDesc{Handle: 1, YUVMatrix: c.reqM, YUVRange: c.reqR}, nil)
				},
				"DMABuf": func(d *nv12Importer) (*graphicscommand.Image, *graphicscommand.Image, graphicsdriver.YUVMatrix, graphicsdriver.YUVRange, error) {
					return graphicscommand.NewExternalDMABufImage(d, graphicsdriver.DMABufDesc{Width: 8, Height: 6, YUVMatrix: c.reqM, YUVRange: c.reqR}, nil)
				},
			}
			for name, imp := range imports {
				d := &nv12Importer{Graphics: render.GraphicsDriver(), y: &planeImage{}, uv: &planeImage{}, found: c.foundM, foundR: c.foundR}
				yImg, uvImg, m, r, err := imp(d)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if m != c.wantM || r != c.wantR {
					t.Errorf("%s: the matrix and range are %d, %d, want %d, %d", name, m, r, c.wantM, c.wantR)
				}
				if w, h := uvImg.Size(); w != 4 || h != 3 {
					t.Errorf("%s: the chroma plane is %dx%d, want 4x3", name, w, h)
				}
				yImg.Dispose()
				uvImg.Dispose()
				flush(t)
				if d.y.disposals != 1 || d.uv.disposals != 1 {
					t.Errorf("%s: Y was disposed %d times and chroma %d times, want once each", name, d.y.disposals, d.uv.disposals)
				}
			}
		})
	}

	// A driver that imports nothing.
	plain := struct{ graphicsdriver.Graphics }{render.GraphicsDriver()}
	if _, _, _, _, err := graphicscommand.NewExternalIOSurfaceImage(plain, graphicsdriver.IOSurfaceDesc{Surface: 1}, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("NewExternalIOSurfaceImage with a driver that imports nothing: %v, want ErrUnsupported", err)
	}
	if _, _, _, _, err := graphicscommand.NewExternalD3DTextureImage(plain, graphicsdriver.D3DSharedTextureDesc{Handle: 1}, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("NewExternalD3DTextureImage with a driver that imports nothing: %v, want ErrUnsupported", err)
	}
	if _, _, _, _, err := graphicscommand.NewExternalDMABufImage(plain, graphicsdriver.DMABufDesc{Width: 8, Height: 6}, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("NewExternalDMABufImage with a driver that imports nothing: %v, want ErrUnsupported", err)
	}
}
