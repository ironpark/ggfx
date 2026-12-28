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
	"image"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// External images (DMA-BUF, IOSurface, D3D shared textures) are read-only: every draw and write
// path must refuse them as a destination up front instead of queueing a draw or write that the
// driver rejects at flush, which would roll back the whole batch.
func TestExternalImageReadOnlyGuards(t *testing.T) {
	dst := &Image{
		external: true,
		width:    4,
		height:   4,
		img:      atlas.NewImage(4, 4, atlas.ImageTypeUnmanaged),
	}
	src := &Image{width: 4, height: 4}
	r := image.Rect(0, 0, 4, 4)

	for name, op := range map[string]func(){
		"DrawTriangles": func() {
			dst.DrawTriangles(
				[graphics.ShaderSrcImageCount]*Image{src},
				make([]float32, 4*graphics.VertexFloatCount),
				[]uint32{0, 1, 2, 1, 2, 3},
				graphicsdriver.BlendSourceOver,
				graphicsdriver.RenderState{},
				r,
				[graphics.ShaderSrcImageCount]image.Rectangle{r},
				nil,
				nil,
				true,
			)
		},
		"DrawQuad": func() {
			dst.DrawQuad(src, graphics.QuadInstance{}, graphicsdriver.BlendSourceOver, r, r, nil)
		},
		"DrawQuads": func() {
			dst.DrawQuads([]*Image{src}, nil, graphicsdriver.BlendSourceOver, r, []image.Rectangle{r}, nil)
		},
		"DrawQuadInstances": func() {
			dst.DrawQuadInstances([]*Image{src}, []graphics.QuadInstance{{}}, graphicsdriver.BlendSourceOver, r, []image.Rectangle{r}, nil)
		},
		"WritePixel": func() {
			dst.WritePixel(0, 0, [4]byte{1, 2, 3, 4})
		},
		"WritePixels": func() {
			dst.WritePixels(make([]byte, 4*4*4), r)
		},
		"Fill": func() {
			dst.Fill(1, 0, 0, 1, r)
		},
		"Clear": func() {
			dst.Clear()
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				got, _ := recover().(string)
				if !strings.Contains(got, "external image") {
					t.Fatalf("%s on an external image: recovered %q, want panic containing %q", name, got, "external image")
				}
			}()
			op()
		})
	}

	// ClearDepth on an external image (which has no depth buffer) must remain a no-op, not panic.
	t.Run("ClearDepthNoOp", func(t *testing.T) {
		dst.ClearDepth(1.0, r)
	})
}
