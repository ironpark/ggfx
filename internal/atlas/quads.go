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
	"image"
	"slices"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// quadIndices are the indices of as many quads as recent frames needed, each quad's four
// vertices following the last's. Guarded by backendsM.
var (
	quadIndices    []uint32
	quadIndicesMax int
	quadIndicesUse recent.Peak
)

// indicesForQuads returns the indices of n quads.
func indicesForQuads(n int) []uint32 {
	if n > quadIndicesMax {
		quadIndicesMax = n
	}
	if need := 6 * n; need > len(quadIndices) {
		quadIndices = slices.Grow(quadIndices, need-len(quadIndices))
		for k := len(quadIndices) / 6; k < n; k++ {
			b := uint32(4 * k)
			quadIndices = append(quadIndices, b, b+1, b+2, b+1, b+2, b+3)
		}
	}
	return quadIndices[:6*n]
}

// shrinkQuadIndices releases oversized quadIndices storage after a burst of large quad batches.
// Caller must hold backendsM.
func shrinkQuadIndices() {
	quadIndicesUse.ObserveNow(quadIndicesMax)
	quadIndicesMax = 0
	const minRetainedQuads = 256
	limit := max(quadIndicesUse.Max(), minRetainedQuads)
	if cap(quadIndices) > recent.ShrinkFactor*6*limit {
		quadIndices = nil
	}
}

// DrawQuads draws quads, quad k of four vertices in vertices from srcs[k] within srcRegions[k],
// as one DrawTriangles a quad would, in order. Quads whose sources share a backend are drawn in
// one command, when the shader reads no source region.
func (i *Image) DrawQuads(srcs []*Image, vertices []float32, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if len(srcs) == 0 {
			return
		}
		deferDrawQuads(i, srcs, vertices, blend, dstRegion, srcRegions, shader)
		return
	}

	i.drawQuads(srcs, vertices, blend, dstRegion, srcRegions, shader)
}

// quadBackends is drawQuads' buffer for the backends of the sources, under backendsM.
var quadBackends []*backend

func (i *Image) drawQuads(srcs []*Image, vertices []float32, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	if len(srcs) == 0 {
		return
	}
	backends := quadBackends[:0]
	for _, src := range srcs {
		if src.backend == nil {
			src.allocate(nil, src.imageType == ImageTypeRegular)
		}
		src.backend.sourceInThisFrame = true
		if !slices.Contains(backends, src.backend) {
			backends = append(backends, src.backend)
		}
	}
	quadBackends = backends[:0]

	i.ensureIsolatedFromSource(backends)
	clear(backends)

	for _, src := range srcs {
		if sharesLiveTexture(i, src) {
			panic("atlas: Image.DrawQuads: source must be different from the receiver")
		}
	}

	r := i.regionWithPadding()
	dstRegion = dstRegion.Add(r.Min)
	dx, dy := float32(r.Min.X), float32(r.Min.Y)

	const quad = 4 * graphics.VertexFloatCount
	gs := shader.ensureShader()
	merge := !gs.ReadsSourceRegions()
	for k := 0; k < len(srcs); {
		// The quads from k to n come from one backend image.
		n := k + 1
		if merge {
			for n < len(srcs) && srcs[n].backend.backendImage == srcs[k].backend.backendImage {
				n++
			}
		}
		var firstSRMin image.Point
		for j := k; j < n; {
			src := srcs[j]
			m := j + 1
			for m < n && srcs[m] == src {
				m++
			}
			sr := src.regionWithPadding()
			if j == k {
				firstSRMin = sr.Min
			}
			if r.Min.X|r.Min.Y|sr.Min.X|sr.Min.Y != 0 {
				graphics.TranslateVertices(vertices[j*quad:m*quad], dx, dy, float32(sr.Min.X), float32(sr.Min.Y))
			}
			if !src.isOnSourceBackend() && src.canBePutOnAtlas() {
				imagesToPutOnSourceBackend.add(src)
			}
			j = m
		}
		var imgs [graphics.ShaderSrcImageCount]*graphicscommand.Image
		imgs[0] = srcs[k].backend.backendImage
		var regions [graphics.ShaderSrcImageCount]image.Rectangle
		if sr := srcRegions[k]; !sr.Empty() {
			regions[0] = sr.Add(firstSRMin)
		}
		i.backend.backendImage.DrawTriangles(imgs, vertices[k*quad:n*quad], indicesForQuads(n-k), blend, graphicsdriver.RenderState{}, dstRegion, regions, gs, nil)
		if !srcRegions[k].Empty() {
			prevSrc := srcs[k]
			prevSR := srcRegions[k]
			prevMin := firstSRMin
			for j := k + 1; j < n; j++ {
				src := srcs[j]
				sr := srcRegions[j]
				if src == prevSrc && sr == prevSR {
					continue
				}
				if sr.Empty() {
					imgs[0].Touch(image.Rectangle{})
					break
				}
				if src != prevSrc {
					prevMin = src.regionWithPadding().Min
					prevSrc = src
				}
				prevSR = sr
				imgs[0].Touch(sr.Add(prevMin))
			}
		}
		k = n
	}
}

// DrawQuadInstances draws axis-aligned quads from srcs[k] within srcRegions[k] via index-free
// instanced rendering, batching consecutive quads whose sources share a backend image.
func (i *Image) DrawQuadInstances(srcs []*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if len(srcs) == 0 {
			return
		}
		deferDrawQuadInstances(i, srcs, quads, blend, dstRegion, srcRegions, shader)
		return
	}

	i.drawQuadInstances(srcs, quads, blend, dstRegion, srcRegions, shader)
}

// DrawQuad draws a single axis-aligned quad from src within srcRegion via index-free instanced rendering.
func (i *Image) DrawQuad(src *Image, quad graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if !inFrame {
		if src == nil {
			return
		}
		deferDrawQuad(i, src, quad, blend, dstRegion, srcRegion, shader)
		return
	}

	i.drawQuad(src, quad, blend, dstRegion, srcRegion, shader)
}

func (i *Image) drawQuad(src *Image, quad graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	if src == nil {
		return
	}
	if src.backend == nil {
		src.allocate(nil, src.imageType == ImageTypeRegular)
	}
	src.backend.sourceInThisFrame = true

	backends := [1]*backend{src.backend}
	i.ensureIsolatedFromSource(backends[:])

	if sharesLiveTexture(i, src) {
		panic("atlas: Image.DrawQuad: source must be different from the receiver")
	}

	r := i.regionWithPadding()
	dstRegion = dstRegion.Add(r.Min)
	sr := src.regionWithPadding()
	dx, dy := float32(r.Min.X), float32(r.Min.Y)
	sx, sy := float32(sr.Min.X), float32(sr.Min.Y)
	quad.DstX0 += dx
	quad.DstY0 += dy
	quad.DstX1 += dx
	quad.DstY1 += dy
	quad.SrcX0 += sx
	quad.SrcY0 += sy
	quad.SrcX1 += sx
	quad.SrcY1 += sy

	if !src.isOnSourceBackend() && src.canBePutOnAtlas() {
		imagesToPutOnSourceBackend.add(src)
	}

	var imgs [graphics.ShaderSrcImageCount]*graphicscommand.Image
	imgs[0] = src.backend.backendImage
	var regions [graphics.ShaderSrcImageCount]image.Rectangle
	if !srcRegion.Empty() {
		regions[0] = srcRegion.Add(sr.Min)
	}
	gs := shader.ensureShader()
	qs := [1]graphics.QuadInstance{quad}
	i.backend.backendImage.DrawQuads(imgs, qs[:], blend, dstRegion, regions, gs, nil)
}

func (i *Image) drawQuadInstances(srcs []*Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegions []image.Rectangle, shader *Shader) {
	if len(srcs) == 0 {
		return
	}
	backends := quadBackends[:0]
	for _, src := range srcs {
		if src.backend == nil {
			src.allocate(nil, src.imageType == ImageTypeRegular)
		}
		src.backend.sourceInThisFrame = true
		if !slices.Contains(backends, src.backend) {
			backends = append(backends, src.backend)
		}
	}
	quadBackends = backends[:0]

	i.ensureIsolatedFromSource(backends)
	clear(backends)

	for _, src := range srcs {
		if sharesLiveTexture(i, src) {
			panic("atlas: Image.DrawQuadInstances: source must be different from the receiver")
		}
	}

	r := i.regionWithPadding()
	dstRegion = dstRegion.Add(r.Min)
	dx, dy := float32(r.Min.X), float32(r.Min.Y)

	gs := shader.ensureShader()
	merge := !gs.ReadsSourceRegions()
	for k := 0; k < len(srcs); {
		n := k + 1
		if merge {
			for n < len(srcs) && srcs[n].backend.backendImage == srcs[k].backend.backendImage {
				n++
			}
		}
		var firstSRMin image.Point
		for j := k; j < n; {
			src := srcs[j]
			m := j + 1
			for m < n && srcs[m] == src {
				m++
			}
			sr := src.regionWithPadding()
			if j == k {
				firstSRMin = sr.Min
			}
			if r.Min.X|r.Min.Y|sr.Min.X|sr.Min.Y != 0 {
				graphics.TranslateQuadInstances(quads[j:m], dx, dy, float32(sr.Min.X), float32(sr.Min.Y))
			}
			if !src.isOnSourceBackend() && src.canBePutOnAtlas() {
				imagesToPutOnSourceBackend.add(src)
			}
			j = m
		}
		var imgs [graphics.ShaderSrcImageCount]*graphicscommand.Image
		imgs[0] = srcs[k].backend.backendImage
		var regions [graphics.ShaderSrcImageCount]image.Rectangle
		if sr := srcRegions[k]; !sr.Empty() {
			regions[0] = sr.Add(firstSRMin)
		}
		i.backend.backendImage.DrawQuads(imgs, quads[k:n], blend, dstRegion, regions, gs, nil)
		if !srcRegions[k].Empty() {
			prevSrc := srcs[k]
			prevSR := srcRegions[k]
			prevMin := firstSRMin
			for j := k + 1; j < n; j++ {
				src := srcs[j]
				sr := srcRegions[j]
				if src == prevSrc && sr == prevSR {
					continue
				}
				if sr.Empty() {
					imgs[0].Touch(image.Rectangle{})
					break
				}
				if src != prevSrc {
					prevMin = src.regionWithPadding().Min
					prevSrc = src
				}
				prevSR = sr
				imgs[0].Touch(sr.Add(prevMin))
			}
		}
		k = n
	}
}

// DrawSameSourceQuadInstances draws axis-aligned quads all sampling src within srcRegion via
// index-free instanced rendering in a single command.
func (i *Image) DrawSameSourceQuadInstances(src *Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	backendsM.Lock()
	defer backendsM.Unlock()

	if len(quads) == 0 || src == nil {
		return
	}
	if !inFrame {
		deferDrawSameSourceQuadInstances(i, src, quads, blend, dstRegion, srcRegion, shader)
		return
	}

	i.drawSameSourceQuadInstances(src, quads, blend, dstRegion, srcRegion, shader)
}

func (i *Image) drawSameSourceQuadInstances(src *Image, quads []graphics.QuadInstance, blend graphicsdriver.Blend, dstRegion image.Rectangle, srcRegion image.Rectangle, shader *Shader) {
	if len(quads) == 0 || src == nil {
		return
	}
	if src.backend == nil {
		src.allocate(nil, src.imageType == ImageTypeRegular)
	}
	src.backend.sourceInThisFrame = true

	backends := [1]*backend{src.backend}
	i.ensureIsolatedFromSource(backends[:])

	if sharesLiveTexture(i, src) {
		panic("atlas: Image.DrawSameSourceQuadInstances: source must be different from the receiver")
	}

	r := i.regionWithPadding()
	dstRegion = dstRegion.Add(r.Min)
	sr := src.regionWithPadding()
	if r.Min.X|r.Min.Y|sr.Min.X|sr.Min.Y != 0 {
		graphics.TranslateQuadInstances(quads, float32(r.Min.X), float32(r.Min.Y), float32(sr.Min.X), float32(sr.Min.Y))
	}

	if !src.isOnSourceBackend() && src.canBePutOnAtlas() {
		imagesToPutOnSourceBackend.add(src)
	}

	var imgs [graphics.ShaderSrcImageCount]*graphicscommand.Image
	imgs[0] = src.backend.backendImage
	var regions [graphics.ShaderSrcImageCount]image.Rectangle
	if !srcRegion.Empty() {
		regions[0] = srcRegion.Add(sr.Min)
	}
	gs := shader.ensureShader()
	i.backend.backendImage.DrawQuads(imgs, quads, blend, dstRegion, regions, gs, nil)
}
