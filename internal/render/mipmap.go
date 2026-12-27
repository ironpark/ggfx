// Copyright 2018 The Ebiten Authors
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
	"fmt"
	"image"
	"math"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

// mipmapLevel is a level of an image's mipmap above 0: the image at 1/2^level of its size.
type mipmapLevel struct {
	// img is the level, or nil for a level that cannot be made.
	img *atlas.Image
	// dirty reports whether the image changed since the level was made.
	dirty bool
	// used is the tick the level was last drawn from.
	used int64
}

// maxUnusedLevelTicks is how many ticks a level may go undrawn from before dropUnusedLevels drops it.
const maxUnusedLevelTicks = recent.Window

// maxMipmapLevel is the highest level a draw samples.
const maxMipmapLevel = 6

func canUseMipmap(imageType atlas.ImageType) bool {
	switch imageType {
	case atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged:
		return true
	}
	return false
}

// dropUnusedLevels deallocates the levels not drawn from for maxUnusedLevelTicks ticks, and reports
// whether any level is left. A level drawn again later is made again. i's mutex must be held.
func (i *Image) dropUnusedLevels(now int64) bool {
	for level, l := range i.levels {
		if now-l.used <= maxUnusedLevelTicks {
			continue
		}
		if l.img != nil {
			l.img.Deallocate()
		}
		delete(i.levels, level)
	}
	if len(i.levels) == 0 {
		i.levels = nil
		return false
	}
	return true
}

func (i *Image) markLevelsDirty() {
	for level, l := range i.levels {
		l.dirty = true
		i.levels[level] = l
	}
}

func (i *Image) deallocateLevels() {
	for _, l := range i.levels {
		if l.img != nil {
			l.img.Deallocate()
		}
	}
	i.levels = nil
}

func (i *Image) setLevel(level int, img *atlas.Image) {
	if i.levels == nil {
		i.levels = map[int]mipmapLevel{}
	}
	i.levels[level] = mipmapLevel{
		img:  img,
		used: recent.Now(),
	}
}

// level returns the image of the given level above 0, made anew if the image changed since, or
// nil if the level cannot be made. i's mutex must be held.
func (i *Image) level(level int) *atlas.Image {
	if level <= 0 {
		panic(fmt.Sprintf("render: invalid mipmap level: %d", level))
	}
	if !canUseMipmap(i.imageType) {
		panic("render: mipmap images for a screen image is not implemented yet")
	}

	l, ok := i.levels[level]
	if ok && l.img != nil && l.img.IsInvalidated() {
		l.img.Deallocate()
		l.img = nil
		l.dirty = true
		delete(i.levels, level)
	}
	if ok && !l.dirty {
		l.used = recent.Now()
		i.levels[level] = l
		return l.img
	}

	var src *atlas.Image
	if level == 1 {
		// The level is made from the image's pixels, with the pending writes applied.
		i.cache.writeBackPixelsIfNeeded(i.img)
		src = i.img
	} else {
		src = i.level(level - 1)
		if src == nil {
			i.setLevel(level, nil)
			return nil
		}
	}
	srcW := sizeForLevel(i.width, level-1)
	srcH := sizeForLevel(i.height, level-1)

	dstW := sizeForLevel(i.width, level)
	dstH := sizeForLevel(i.height, level)
	if dstW == 0 || dstH == 0 {
		i.setLevel(level, nil)
		return nil
	}
	// An atlas image panics with a too big size when actual allocation happens.
	// 4096 should be a safe size in most environments (#1399).
	// Unfortunately a precise max image size cannot be obtained here since this requires GPU access.
	if dstW > 4096 || dstH > 4096 {
		i.setLevel(level, nil)
		return nil
	}

	// As the level is overwritten, the one it replaces doesn't have to be cleared.
	s := l.img
	if s == nil {
		s = atlas.NewImageWithFormat(dstW, dstH, i.imageType, i.format)
	}

	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromSrcAndMatrix(vs[:], 0, 0, float32(srcW), float32(srcH), 0.5, 0, 0, 0.5, 0, 0, 1, 1, 1, 1)
	dstRegion := image.Rect(0, 0, dstW, dstH)
	srcRegion := image.Rect(0, 0, srcW, srcH)
	s.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs[:], graphics.QuadIndices(), graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dstRegion, [graphics.ShaderSrcImageCount]image.Rectangle{srcRegion}, atlas.LinearFilterShader(), nil)
	i.setLevel(level, s)
	return s
}

func sizeForLevel(x int, level int) int {
	for range level {
		x /= 2
		if x == 0 {
			return 0
		}
	}
	return x
}

// isMipmapRegionAligned reports whether r can safely sample from mipmap level L of a
// srcW x srcH parent without bleeding neighboring pixels outside r or exceeding the
// floor(w/2) coverage generated at level L, assuming the shader does not clamp/wrap against
// the scaled source region (AddressUnsafe).
func isMipmapRegionAligned(r image.Rectangle, srcW, srcH, level int) bool {
	return isMipmapRegionAlignedForMode(r, srcW, srcH, level, false)
}

// isMipmapRegionAlignedForMode reports whether r can safely sample from mipmap level L of a
// srcW x srcH parent.
//
// An empty region is an unused-slot sentinel and imposes no alignment constraint. When the
// shader does not read source regions (e.g. AddressUnsafe), a region covering the entire parent
// keeps mipmap sampling as long as dividing level-0 coordinates [0, srcW] by 2^L does not exceed
// covW + 0.5 (i.e. srcW%(1<<L) <= 1<<(L-1) and srcH%(1<<L) <= 1<<(L-1)) so FilterLinear's
// p1 = src_pos + 0.5 tap stays strictly inside [0, ox+covW+1) for every interior pixel center
// and never crosses the 1px transparent atlas padding into a neighbor image.
// When the shader reads source regions (e.g. AddressClampToZero / AddressRepeat) or r is a strict
// sub-image, both Min and Max must align to the 2^L texel grid and stay completely within
// [0, sizeForLevel(srcW, L)<<L] x [0, sizeForLevel(srcH, L)<<L] so right/bottom odd tails are
// neither clipped to zero nor wrapped early.
func isMipmapRegionAlignedForMode(r image.Rectangle, srcW, srcH, level int, readsSrcRegions bool) bool {
	if level <= 0 || r.Empty() {
		return true
	}
	covW := sizeForLevel(srcW, level)
	covH := sizeForLevel(srcH, level)
	if covW <= 0 || covH <= 0 {
		return false
	}
	mask := (1 << level) - 1
	if !readsSrcRegions && r == image.Rect(0, 0, srcW, srcH) {
		half := 1 << (level - 1)
		return srcW&mask <= half && srcH&mask <= half
	}
	if r.Min.X&mask != 0 || r.Min.Y&mask != 0 || r.Max.X&mask != 0 || r.Max.Y&mask != 0 {
		return false
	}
	return r.Min.X >= 0 && r.Min.Y >= 0 && r.Max.X <= covW<<level && r.Max.Y <= covH<<level
}

// clampMipmapLevelForRegion returns the highest mipmap level in [0, min(requestedLevel, maxMipmapLevel)]
// for which r satisfies the 2^L alignment and coverage invariant on a srcW x srcH parent.
func clampMipmapLevelForRegion(r image.Rectangle, srcW, srcH, requestedLevel int) int {
	return clampMipmapLevelForMode(r, srcW, srcH, requestedLevel, false)
}

// clampMipmapLevelForMode is clampMipmapLevelForRegion parameterized by whether the shader reads
// source regions (AddressClampToZero / AddressRepeat / custom shaders using src_origins/src_sizes).
func clampMipmapLevelForMode(r image.Rectangle, srcW, srcH, requestedLevel int, readsSrcRegions bool) int {
	for level := min(requestedLevel, maxMipmapLevel); level > 0; level-- {
		if isMipmapRegionAlignedForMode(r, srcW, srcH, level, readsSrcRegions) {
			return level
		}
	}
	return 0
}

// scaleMipmapRegion scales a level-0 source region to a mipmap level of size maxW by maxH.
func scaleMipmapRegion(r image.Rectangle, level, maxW, maxH int) image.Rectangle {
	if r.Empty() || maxW <= 0 || maxH <= 0 {
		return image.Rectangle{}
	}
	minX := min(max(r.Min.X>>level, 0), maxW)
	minY := min(max(r.Min.Y>>level, 0), maxH)
	maxX := min(max(r.Max.X>>level, 0), maxW)
	maxY := min(max(r.Max.Y>>level, 0), maxH)
	if maxX <= minX && minX < maxW {
		maxX = minX + 1
	}
	if maxY <= minY && minY < maxH {
		maxY = minY + 1
	}
	return image.Rect(minX, minY, maxX, maxY)
}

// mipmapLevelFor returns the level a draw of the triangles samples its source from: the lowest any
// edge of them asks for.
func mipmapLevelFor(vertices []float32, indices []uint32) int {
	const n = graphics.VertexFloatCount
	level := math.MaxInt32
	for i := 0; i < len(indices); i += 3 {
		v0 := vertices[n*indices[i]:]
		v1 := vertices[n*indices[i+1]:]
		v2 := vertices[n*indices[i+2]:]
		level = min(level,
			mipmapLevelFromDistance(v0[0], v0[1], v1[0], v1[1], v0[2], v0[3], v1[2], v1[3]),
			mipmapLevelFromDistance(v1[0], v1[1], v2[0], v2[1], v1[2], v1[3], v2[2], v2[3]),
			mipmapLevelFromDistance(v2[0], v2[1], v0[0], v0[1], v2[2], v2[3], v0[2], v0[3]))
		if level == 0 {
			break
		}
	}
	if level == math.MaxInt32 {
		panic("render: the mipmap level must be calculated at least once but not")
	}
	return level
}

// mipmapScaleThreshold is the squared linear scale below which a linear-filtered draw uses a
// mipmap level above 0 (0.25 corresponds to 0.5x linear scale).
const mipmapScaleThreshold = 0.25

// mipmapLevelFromScale returns the mipmap level for a squared scale d/s before clamping to the
// source size or maxMipmapLevel.
func mipmapLevelFromScale(scale float32) int {
	// Scale can be infinite when the specified scale is extremely big (#1398),
	// or zero when it is extremely small (#1398).
	if math.IsInf(float64(scale), 0) || scale == 0 || math.IsNaN(float64(scale)) {
		return 0
	}

	var level int
	for scale < mipmapScaleThreshold {
		level++
		scale *= 4
	}
	return level
}

// QuadUsesMipmap reports whether a single quad of four vertices (4 * graphics.VertexFloatCount
// floats) drawn with linear filtering selects a mipmap level above 0.
func QuadUsesMipmap(vertices []float32) bool {
	return mipmapLevelFor(vertices, graphics.QuadIndices()) > 0
}

// QuadInstanceUsesMipmap reports whether an axis-aligned QuadInstance drawn with linear filtering
// selects a mipmap level above 0. It matches expanding q via graphics.ExpandQuadInstances and
// calling QuadUsesMipmap bit for bit without allocating or expanding vertices.
func QuadInstanceUsesMipmap(q graphics.QuadInstance) bool {
	dx := q.DstX1 - q.DstX0
	dy := q.DstY1 - q.DstY0
	sx := q.SrcX1 - q.SrcX0
	sy := q.SrcY1 - q.SrcY0
	if sx == 0 || sy == 0 {
		return false
	}

	sx2 := sx * sx
	sy2 := sy * sy
	if !(sx2 > 0 && sy2 > 0) {
		return false
	}

	dx2 := dx * dx
	dy2 := dy * dy
	scaleX := dx2 / sx2
	if !(scaleX > 0 && scaleX < mipmapScaleThreshold) {
		return false
	}
	scaleY := dy2 / sy2
	if !(scaleY > 0 && scaleY < mipmapScaleThreshold) {
		return false
	}
	// Evaluate the diagonal edge too so float32 rounding or sum overflow (e.g. sx2+sy2 -> +Inf)
	// matches QuadUsesMipmap bit for bit.
	scaleDiag := (dx2 + dy2) / (sx2 + sy2)
	if !(scaleDiag > 0 && scaleDiag < mipmapScaleThreshold) {
		return false
	}

	w := int(math.Abs(float64(sx)))
	h := int(math.Abs(float64(sy)))
	if (w > 0 && sizeForLevel(w, 1) == 0) || (h > 0 && sizeForLevel(h, 1) == 0) {
		return false
	}
	return true
}

// mipmapLevelFromDistance returns an appropriate mipmap level for the given distance.
func mipmapLevelFromDistance(dx0, dy0, dx1, dy1, sx0, sy0, sx1, sy1 float32) int {
	d := (dx1-dx0)*(dx1-dx0) + (dy1-dy0)*(dy1-dy0)
	s := (sx1-sx0)*(sx1-sx0) + (sy1-sy0)*(sy1-sy0)
	if s == 0 {
		return 0
	}
	level := mipmapLevelFromScale(d / s)

	if level > 0 {
		// If the image can be scaled into 0 size, adjust the level. (#839)
		w := int(math.Abs(float64(sx1 - sx0)))
		h := int(math.Abs(float64(sy1 - sy0)))
		for level >= 0 {
			if (w > 0 && sizeForLevel(w, level) == 0) || (h > 0 && sizeForLevel(h, level) == 0) {
				level--
				continue
			}
			break
		}

		if level < 0 {
			// As the render source is too small, nothing is rendered.
			return 0
		}
	}

	return min(level, maxMipmapLevel)
}
