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
	"cmp"
	"image"
	"slices"
	"sync"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	minPooledQuadScratch  = 256
	maxPooledQuadScratch  = 1 << 18 // 262,144 quads
	maxPooledQuadVertices = 1 << 22 // 4,194,304 floats (16 MiB)
)

// quadScratch is what DrawQuads / DrawQuadInstances keep their temporary lists in.
type quadScratch struct {
	locked   []*Image
	imgs     []*atlas.Image
	vertices []float32
	quads    []graphics.QuadInstance
	regions  []image.Rectangle

	lockedUse   recent.Peak
	imgsUse     recent.Peak
	verticesUse recent.Peak
	quadsUse    recent.Peak
	regionsUse  recent.Peak
}

var quadScratches = sync.Pool{New: func() any { return new(quadScratch) }}

func trimQuadScratch[T any](s []T, use *recent.Peak, minCap, hardLimit int) []T {
	if cap(s) > hardLimit {
		return nil
	}
	use.ObserveNow(len(s))
	limit := max(use.Max(), minCap)
	if cap(s) > recent.ShrinkFactor*limit {
		return nil
	}
	return s[:0]
}

func putQuadScratch(s *quadScratch) {
	clear(s.locked)
	s.locked = trimQuadScratch(s.locked, &s.lockedUse, minPooledQuadScratch, maxPooledQuadScratch)
	clear(s.imgs)
	s.imgs = trimQuadScratch(s.imgs, &s.imgsUse, minPooledQuadScratch, maxPooledQuadScratch)
	if cap(s.vertices) > 0 {
		s.vertices = trimQuadScratch(s.vertices, &s.verticesUse, minPooledQuadScratch*4*graphics.VertexFloatCount, maxPooledQuadVertices)
	}
	if cap(s.quads) > 0 {
		s.quads = trimQuadScratch(s.quads, &s.quadsUse, minPooledQuadScratch, maxPooledQuadScratch)
	}
	if cap(s.regions) > 0 {
		s.regions = trimQuadScratch(s.regions, &s.regionsUse, minPooledQuadScratch, maxPooledQuadScratch)
	}
	quadScratches.Put(s)
}

// panicNV12QuadSource panics for a quad draw from an NV12 external image. A quad draw has one
// source texture and a shader without uniforms, and an NV12 image is two planes converted with a
// matrix: it is drawn with DrawTriangles and one of the NV12 shaders (see atlas.NV12Shader).
// Drawing its Y plane as RGBA instead would show garbage without a word, so the draw is refused
// up front, before anything is locked or queued.
func panicNV12QuadSource(caller string) {
	panic("render: Image." + caller + ": an NV12 external image cannot be drawn as a quad; draw it with DrawTriangles and an NV12 shader")
}

// DrawQuads draws quads, quad k of four vertices in vertices from srcs[k] within srcRegions[k],
// as one DrawTriangles a quad would with canSkipMipmap, in order: the vertices are in the
// sources' own coordinates. A source may be listed more than once, and none may be i.
func (i *Image) DrawQuads(srcs []*Image, vertices []float32, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *atlas.Shader) {
	if i.external {
		panic("render: cannot draw into an external image")
	}
	if len(srcs) == 0 {
		return
	}
	s := quadScratches.Get().(*quadScratch)
	defer putQuadScratch(s)

	// Lock the destination and each source once, in the order of their IDs, as imagesLocker
	// does. Deduplicate consecutive identical sources (the common case for glyph/sprite batches)
	// before sorting so single-atlas batches skip slices.SortFunc.
	locked := append(s.locked[:0], i)
	var prev *Image
	for _, src := range srcs {
		if src == i {
			s.locked = locked
			panic("render: Image.DrawQuads: source images must be different from the receiver")
		}
		if src != prev {
			if src.nv12 {
				s.locked = locked
				panicNV12QuadSource("DrawQuads")
			}
			locked = append(locked, src)
			prev = src
		}
	}
	if len(locked) == 2 {
		if locked[0].id > locked[1].id {
			locked[0], locked[1] = locked[1], locked[0]
		}
	} else if len(locked) > 2 {
		slices.SortFunc(locked, func(a, b *Image) int { return cmp.Compare(a.id, b.id) })
		locked = slices.Compact(locked)
	}
	s.locked = locked
	for _, img := range locked {
		img.mu.Lock()
	}
	defer func() {
		for _, img := range slices.Backward(locked) {
			img.mu.Unlock()
		}
	}()

	if i.disposed.Load() {
		return
	}

	var anyDisposed bool
	for _, img := range locked {
		if img != i && img.disposed.Load() {
			anyDisposed = true
			break
		}
	}

	imgs := slices.Grow(s.imgs[:0], len(srcs))
	verts := vertices
	regs := srcRegions
	if anyDisposed {
		const quad = 4 * graphics.VertexFloatCount
		verts = s.vertices[:0]
		regs = s.regions[:0]
		for k, src := range srcs {
			if src.disposed.Load() {
				continue
			}
			imgs = append(imgs, src.img)
			verts = append(verts, vertices[k*quad:(k+1)*quad]...)
			regs = append(regs, srcRegions[k])
		}
		s.imgs = imgs
		s.vertices = verts
		s.regions = regs
		if len(imgs) == 0 {
			return
		}
	} else {
		for _, src := range srcs {
			imgs = append(imgs, src.img)
		}
		s.imgs = imgs
	}

	i.lastBlend = blend

	// As in drawTriangles, pending pixel writes go to the GPU first—once per unique live image.
	for _, img := range locked {
		if img == i {
			i.cache.writeBackPixelsBeforeReset(i.img)
		} else if !img.disposed.Load() {
			img.cache.writeBackPixelsIfNeeded(img.img)
		}
	}

	i.hasScreenWritePixels = false
	i.img.DrawQuads(imgs, verts, blend, dstRegion, regs, shader)

	i.cache.reset()
	i.markLevelsDirty()
}

// DrawQuad draws a single axis-aligned quad from src onto i without mipmaps via index-free
// instanced rendering.
func (i *Image) DrawQuad(src *Image, quad graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *atlas.Shader) {
	if i.external {
		panic("render: cannot draw into an external image")
	}
	if src == nil {
		return
	}
	if src.nv12 {
		panicNV12QuadSource("DrawQuad")
	}
	if src == i {
		panic("render: Image.DrawQuad: source image must be different from the receiver")
	}
	var l imagesLocker
	l.lock(i, [graphics.ShaderSrcImageCount]*Image{src})
	defer l.unlock()

	if i.disposed.Load() || src.disposed.Load() {
		return
	}

	i.lastBlend = blend
	src.cache.writeBackPixelsIfNeeded(src.img)
	i.cache.writeBackPixelsBeforeReset(i.img)

	i.hasScreenWritePixels = false
	i.img.DrawQuad(src.img, quad, blend, dstRegion, srcRegion, shader)

	i.cache.reset()
	i.markLevelsDirty()
}

// DrawQuadInstances draws axis-aligned quads from srcs[k] within srcRegions[k] via index-free
// instanced rendering.
func (i *Image) DrawQuadInstances(srcs []*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *atlas.Shader) {
	if i.external {
		panic("render: cannot draw into an external image")
	}
	if len(srcs) == 0 {
		return
	}
	s := quadScratches.Get().(*quadScratch)
	defer putQuadScratch(s)

	locked := append(s.locked[:0], i)
	var prev *Image
	for _, src := range srcs {
		if src == i {
			s.locked = locked
			panic("render: Image.DrawQuadInstances: source images must be different from the receiver")
		}
		if src != prev {
			if src.nv12 {
				s.locked = locked
				panicNV12QuadSource("DrawQuadInstances")
			}
			locked = append(locked, src)
			prev = src
		}
	}
	if len(locked) == 2 {
		if locked[0].id > locked[1].id {
			locked[0], locked[1] = locked[1], locked[0]
		}
	} else if len(locked) > 2 {
		slices.SortFunc(locked, func(a, b *Image) int { return cmp.Compare(a.id, b.id) })
		locked = slices.Compact(locked)
	}
	s.locked = locked
	for _, img := range locked {
		img.mu.Lock()
	}
	defer func() {
		for _, img := range slices.Backward(locked) {
			img.mu.Unlock()
		}
	}()

	if i.disposed.Load() {
		return
	}

	var anyDisposed bool
	for _, img := range locked {
		if img != i && img.disposed.Load() {
			anyDisposed = true
			break
		}
	}

	imgs := slices.Grow(s.imgs[:0], len(srcs))
	qs := quads
	regs := srcRegions
	if anyDisposed {
		qs = s.quads[:0]
		regs = s.regions[:0]
		for k, src := range srcs {
			if src.disposed.Load() {
				continue
			}
			imgs = append(imgs, src.img)
			qs = append(qs, quads[k])
			regs = append(regs, srcRegions[k])
		}
		s.imgs = imgs
		s.quads = qs
		s.regions = regs
		if len(imgs) == 0 {
			return
		}
	} else {
		for _, src := range srcs {
			imgs = append(imgs, src.img)
		}
		s.imgs = imgs
	}

	i.lastBlend = blend

	for _, img := range locked {
		if img == i {
			i.cache.writeBackPixelsBeforeReset(i.img)
		} else if !img.disposed.Load() {
			img.cache.writeBackPixelsIfNeeded(img.img)
		}
	}

	i.hasScreenWritePixels = false
	i.img.DrawQuadInstances(imgs, qs, blend, dstRegion, regs, shader)

	i.cache.reset()
	i.markLevelsDirty()
}
