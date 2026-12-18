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

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// External DMA-BUF images are read-only: every quad fast path must refuse them as a destination
// up front instead of queueing a draw the driver rejects at flush, which would roll back the
// whole batch.
func TestQuadDrawsIntoExternalImagePanic(t *testing.T) {
	dst := &Image{external: true, width: 4, height: 4}
	src := &Image{width: 4, height: 4}
	r := image.Rect(0, 0, 4, 4)
	for name, draw := range map[string]func(){
		"DrawQuad": func() {
			dst.DrawQuad(src, graphics.QuadInstance{}, graphicsdriver.BlendSourceOver, r, r, nil)
		},
		"DrawQuads": func() {
			dst.DrawQuads([]*Image{src}, nil, graphicsdriver.BlendSourceOver, r, []image.Rectangle{r}, nil)
		},
		"DrawQuadInstances": func() {
			dst.DrawQuadInstances([]*Image{src}, []graphics.QuadInstance{{}}, graphicsdriver.BlendSourceOver, r, []image.Rectangle{r}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				got, _ := recover().(string)
				if !strings.Contains(got, "external DMA-BUF") {
					t.Fatalf("%s into an external image: recovered %q, want the external-image panic", name, got)
				}
			}()
			draw()
		})
	}
}
