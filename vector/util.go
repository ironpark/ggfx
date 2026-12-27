// Copyright 2022 The Ebitengine Authors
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

package vector

import (
	"image"
	"image/color"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/pool"
	"github.com/ironpark/ggfx/internal/recent"
)

// theWhiteSubImage is what whiteSubImage returns, until it is lost.
var theWhiteSubImage atomic.Pointer[ggfx.Image]

func init() {
	theWhiteSubImage.Store(newWhiteSubImage())
}

func newWhiteSubImage() *ggfx.Image {
	whiteImage := ggfx.NewImage(3, 3)
	b := whiteImage.Bounds()
	pix := make([]byte, 4*b.Dx()*b.Dy())
	for i := range pix {
		pix[i] = 0xff
	}
	// This is hacky, but WritePixels is better than Fill in term of automatic texture packing.
	whiteImage.WritePixels(pix)
	return whiteImage.SubImage(image.Rect(1, 1, 2, 2)).(*ggfx.Image)
}

// whiteSubImage returns the white image that the shapes are drawn from.
func whiteSubImage() *ggfx.Image {
	img := theWhiteSubImage.Load()
	if !isLost(img) {
		return img
	}
	// The lost one is left to the garbage collector, as another goroutine might be drawing from it.
	theWhiteSubImage.CompareAndSwap(img, newWhiteSubImage())
	return theWhiteSubImage.Load()
}

// isLost reports whether the GPU's resources of img are gone, as they are if a frame that made or
// drew them failed. The images that vector keeps are replaced then, as no app can do it.
func isLost(img *ggfx.Image) bool {
	return imageHooks.Render(img).IsInvalidated()
}

var (
	theCachedVerticesForUtil    []ggfx.Vertex
	theCachedIndicesForUtil     []uint32
	theCachedVerticesForUtilUse recent.Peak
	theCachedIndicesForUtilUse  recent.Peak
	theCacheForUtilM            sync.Mutex

	// theUtilScratchRetained reports whether theCachedVerticesForUtil or theCachedIndicesForUtil
	// holds backing capacity, readable without theCacheForUtilM during idle sweeps.
	theUtilScratchRetained atomic.Bool
)

func useCachedVerticesAndIndicesForUtil(fn func([]ggfx.Vertex, []uint32) (vs []ggfx.Vertex, is []uint32)) {
	theCacheForUtilM.Lock()
	defer theCacheForUtilM.Unlock()
	vs, is := fn(theCachedVerticesForUtil[:0], theCachedIndicesForUtil[:0])
	theCachedVerticesForUtil = shrinkVectorBuf(vs, len(vs), &theCachedVerticesForUtilUse, minRetainedVectorVertices)
	theCachedIndicesForUtil = shrinkVectorBuf(is, len(is), &theCachedIndicesForUtilUse, minRetainedVectorIndices)
	theUtilScratchRetained.Store(cap(theCachedVerticesForUtil) > 0 || cap(theCachedIndicesForUtil) > 0)
}

func shrinkUtilScratch(now int64) {
	if !theUtilScratchRetained.Load() {
		return
	}
	theCacheForUtilM.Lock()
	defer theCacheForUtilM.Unlock()
	theCachedVerticesForUtil = shrinkIdleVectorBuf(theCachedVerticesForUtil, now, &theCachedVerticesForUtilUse, minRetainedVectorVertices)
	theCachedIndicesForUtil = shrinkIdleVectorBuf(theCachedIndicesForUtil, now, &theCachedIndicesForUtilUse, minRetainedVectorIndices)
	theUtilScratchRetained.Store(cap(theCachedVerticesForUtil) > 0 || cap(theCachedIndicesForUtil) > 0)
}

func circleVertexCount(r float32) int {
	const (
		minCircleVertexCount = 4
		maxCircleVertexCount = 8192
	)

	if !isRegularF32(r) || r <= 0 {
		return 0
	}

	// At this count, the error from approximating a circle is comparable to
	// float32 precision, so additional vertices cannot meaningfully improve it.
	if float64(r) >= maxCircleVertexCount/math.Pi {
		return maxCircleVertexCount
	}
	return max(minCircleVertexCount, int(math.Ceil(math.Pi*float64(r))))
}

func isFiniteGeoMUnitSquare(g *ggfx.GeoM) bool {
	for _, pt := range [4][2]float64{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
		x, y := g.Apply(pt[0], pt[1])
		if !isRegularF32(float32(x)) || !isRegularF32(float32(y)) {
			return false
		}
	}
	return true
}

var (
	thePathPool = pool.Pool[*Path]{
		New: func() *Path {
			return &Path{}
		},
	}
)

// StrokeLine strokes a line (x0, y0)-(x1, y1) with the specified width and color.
func StrokeLine(dst *ggfx.Image, x0, y0, x1, y1 float32, strokeWidth float32, clr color.Color, antialias bool) {
	if antialias {
		path := thePathPool.Get()
		defer func() {
			path.Reset()
			thePathPool.Put(path)
		}()
		path.MoveTo(x0, y0)
		path.LineTo(x1, y1)
		strokeOp := &StrokeOptions{}
		strokeOp.Width = strokeWidth
		drawOp := &DrawPathOptions{}
		drawOp.AntiAlias = true
		drawOp.ColorScale.ScaleWithColor(clr)
		StrokePath(dst, path, strokeOp, drawOp)
		return
	}

	if !isRegularF32(x0) || !isRegularF32(y0) || !isRegularF32(x1) || !isRegularF32(y1) || !isRegularF32(strokeWidth) {
		return
	}
	if strokeWidth <= 0 || (x0 == x1 && y0 == y1) {
		return
	}
	dx, dy := x1-x0, y1-y0
	if !isRegularF32(dx) || !isRegularF32(dy) {
		return
	}
	length := math.Hypot(float64(dx), float64(dy))
	if !isRegularF32(float32(length)) || length == 0 {
		return
	}

	// Use a regular DrawImage for batching.
	op := &ggfx.DrawImageOptions{}
	op.GeoM.Scale(length, float64(strokeWidth))
	op.GeoM.Translate(0, -float64(strokeWidth)/2)
	op.GeoM.Rotate(math.Atan2(float64(dy), float64(dx)))
	op.GeoM.Translate(float64(x0), float64(y0))
	if !isFiniteGeoMUnitSquare(&op.GeoM) {
		return
	}
	op.ColorScale.ScaleWithColor(clr)
	dst.DrawImage(whiteSubImage(), op)
}

// FillRect fills a rectangle with the specified width and color.
func FillRect(dst *ggfx.Image, x, y, width, height float32, clr color.Color, antialias bool) {
	if !isRegularF32(x) || !isRegularF32(y) || !isRegularF32(width) || !isRegularF32(height) {
		return
	}
	if width == 0 || height == 0 {
		return
	}
	if !isRegularF32(x+width) || !isRegularF32(y+height) {
		return
	}

	if antialias {
		path := thePathPool.Get()
		defer func() {
			path.Reset()
			thePathPool.Put(path)
		}()
		path.MoveTo(x, y)
		path.LineTo(x, y+height)
		path.LineTo(x+width, y+height)
		path.LineTo(x+width, y)
		drawOp := &DrawPathOptions{}
		drawOp.AntiAlias = true
		drawOp.ColorScale.ScaleWithColor(clr)
		FillPath(dst, path, nil, drawOp)
		return
	}

	// Use a regular DrawImage for batching.
	op := &ggfx.DrawImageOptions{}
	op.GeoM.Scale(float64(width), float64(height))
	op.GeoM.Translate(float64(x), float64(y))
	op.ColorScale.ScaleWithColor(clr)
	dst.DrawImage(whiteSubImage(), op)
}

// StrokeRect strokes a rectangle with the specified width and color.
func StrokeRect(dst *ggfx.Image, x, y, width, height float32, strokeWidth float32, clr color.Color, antialias bool) {
	if !isRegularF32(x) || !isRegularF32(y) || !isRegularF32(width) || !isRegularF32(height) || !isRegularF32(strokeWidth) {
		return
	}
	if strokeWidth <= 0 || (width == 0 && height == 0) {
		return
	}
	if !isRegularF32(x+width) || !isRegularF32(y+height) {
		return
	}
	if width < 0 {
		x += width
		width = -width
	}
	if height < 0 {
		y += height
		height = -height
	}

	half := strokeWidth / 2
	left := x - half
	top := y - half
	outerW := width + strokeWidth
	outerH := height + strokeWidth
	if !isRegularF32(left) || !isRegularF32(top) || !isRegularF32(outerW) || !isRegularF32(outerH) ||
		!isRegularF32(left+outerW) || !isRegularF32(top+outerH) ||
		!isRegularF32(x+width+half) || !isRegularF32(y+height+half) ||
		!isRegularF32(x+width-half) || !isRegularF32(y+height-half) || !isRegularF32(y+half) {
		return
	}

	if strokeWidth >= width || strokeWidth >= height {
		FillRect(dst, left, top, outerW, outerH, clr, antialias)
		return
	}

	if antialias {
		path := thePathPool.Get()
		defer func() {
			path.Reset()
			thePathPool.Put(path)
		}()
		path.MoveTo(x, y)
		path.LineTo(x, y+height)
		path.LineTo(x+width, y+height)
		path.LineTo(x+width, y)
		path.Close()
		strokeOp := &StrokeOptions{}
		strokeOp.Width = strokeWidth
		strokeOp.MiterLimit = 10
		drawOp := &DrawPathOptions{}
		drawOp.AntiAlias = true
		drawOp.ColorScale.ScaleWithColor(clr)
		StrokePath(dst, path, strokeOp, drawOp)
		return
	}

	// Use a regular DrawImage for batching.
	{
		// Render the top side.
		op := &ggfx.DrawImageOptions{}
		op.GeoM.Scale(float64(outerW), float64(strokeWidth))
		op.GeoM.Translate(float64(left), float64(top))
		op.ColorScale.ScaleWithColor(clr)
		dst.DrawImage(whiteSubImage(), op)
	}
	{
		// Render the left side.
		op := &ggfx.DrawImageOptions{}
		op.GeoM.Scale(float64(strokeWidth), float64(height-strokeWidth))
		op.GeoM.Translate(float64(left), float64(y+half))
		op.ColorScale.ScaleWithColor(clr)
		dst.DrawImage(whiteSubImage(), op)
	}
	{
		// Render the right side.
		op := &ggfx.DrawImageOptions{}
		op.GeoM.Scale(float64(strokeWidth), float64(height-strokeWidth))
		op.GeoM.Translate(float64(x+width-half), float64(y+half))
		op.ColorScale.ScaleWithColor(clr)
		dst.DrawImage(whiteSubImage(), op)
	}
	{
		// Render the bottom side.
		op := &ggfx.DrawImageOptions{}
		op.GeoM.Scale(float64(outerW), float64(strokeWidth))
		op.GeoM.Translate(float64(left), float64(y+height-half))
		op.ColorScale.ScaleWithColor(clr)
		dst.DrawImage(whiteSubImage(), op)
	}
}

// FillCircle fills a circle with the specified center position (cx, cy), the radius (r) and color.
func FillCircle(dst *ggfx.Image, cx, cy, r float32, clr color.Color, antialias bool) {
	if !isRegularF32(cx) || !isRegularF32(cy) || !isRegularF32(r) {
		return
	}
	if r <= 0 {
		return
	}
	if !isRegularF32(cx+r) || !isRegularF32(cx-r) || !isRegularF32(cy+r) || !isRegularF32(cy-r) {
		return
	}

	if antialias {
		path := thePathPool.Get()
		defer func() {
			path.Reset()
			thePathPool.Put(path)
		}()
		path.Arc(cx, cy, r, 0, 2*math.Pi, Clockwise)
		drawOp := &DrawPathOptions{}
		drawOp.AntiAlias = true
		drawOp.ColorScale.ScaleWithColor(clr)
		FillPath(dst, path, nil, drawOp)
		return
	}

	count := circleVertexCount(r)
	if count == 0 {
		return
	}

	// Use a regular DrawTriangles for batching.
	cr, cg, cb, ca := clr.RGBA()
	crf := float32(cr) / 0xffff
	cgf := float32(cg) / 0xffff
	cbf := float32(cb) / 0xffff
	caf := float32(ca) / 0xffff
	useCachedVerticesAndIndicesForUtil(func(vs []ggfx.Vertex, is []uint32) ([]ggfx.Vertex, []uint32) {
		vs = slices.Grow(vs, count)
		is = slices.Grow(is, 3*(count-2))
		step := 2 * math.Pi / float64(count)
		ds, dc := math.Sincos(step)
		sin, cos := 0.0, 1.0
		for i := range count {
			if i > 0 {
				if i&63 == 0 {
					sin, cos = math.Sincos(float64(i) * step)
				} else {
					sin, cos = sin*dc+cos*ds, cos*dc-sin*ds
				}
			}
			x := cx + r*float32(cos)
			y := cy + r*float32(sin)
			vs = append(vs, ggfx.Vertex{
				DstX:   x,
				DstY:   y,
				SrcX:   1,
				SrcY:   1,
				ColorR: crf,
				ColorG: cgf,
				ColorB: cbf,
				ColorA: caf,
			})
			if i > 1 {
				idx := uint32(len(vs))
				is = append(is, 0, idx-1, idx-2)
			}
		}
		op := &ggfx.DrawTrianglesOptions{}
		op.ColorScaleMode = ggfx.ColorScaleModePremultipliedAlpha
		dst.DrawTriangles(vs, is, whiteSubImage(), op)
		return vs, is
	})
}

// StrokeCircle strokes a circle with the specified center position (cx, cy), the radius (r), width and color.
func StrokeCircle(dst *ggfx.Image, cx, cy, r float32, strokeWidth float32, clr color.Color, antialias bool) {
	if !isRegularF32(cx) || !isRegularF32(cy) || !isRegularF32(r) || !isRegularF32(strokeWidth) {
		return
	}
	if strokeWidth <= 0 || r <= 0 {
		return
	}
	half := strokeWidth / 2
	outerR := r + half
	if !isRegularF32(outerR) ||
		!isRegularF32(cx+outerR) || !isRegularF32(cx-outerR) ||
		!isRegularF32(cy+outerR) || !isRegularF32(cy-outerR) {
		return
	}

	if half >= r {
		FillCircle(dst, cx, cy, outerR, clr, antialias)
		return
	}

	if antialias {
		path := thePathPool.Get()
		defer func() {
			path.Reset()
			thePathPool.Put(path)
		}()
		path.Arc(cx, cy, r, 0, 2*math.Pi, Clockwise)
		path.Close()
		strokeOp := &StrokeOptions{}
		strokeOp.Width = strokeWidth
		strokeOp.LineJoin = LineJoinRound
		drawOp := &DrawPathOptions{}
		drawOp.AntiAlias = true
		drawOp.ColorScale.ScaleWithColor(clr)
		StrokePath(dst, path, strokeOp, drawOp)
		return
	}

	count := circleVertexCount(outerR)
	if count == 0 {
		return
	}

	innerR := r - half
	// Use a regular DrawTriangles for batching.
	cr, cg, cb, ca := clr.RGBA()
	crf := float32(cr) / 0xffff
	cgf := float32(cg) / 0xffff
	cbf := float32(cb) / 0xffff
	caf := float32(ca) / 0xffff
	useCachedVerticesAndIndicesForUtil(func(vs []ggfx.Vertex, is []uint32) ([]ggfx.Vertex, []uint32) {
		vs = slices.Grow(vs, 2*count)
		is = slices.Grow(is, 6*count)
		total := uint32(2 * count)
		step := 2 * math.Pi / float64(count)
		ds, dc := math.Sincos(step)
		sin, cos := 0.0, 1.0
		for i := range count {
			if i > 0 {
				if i&63 == 0 {
					sin, cos = math.Sincos(float64(i) * step)
				} else {
					sin, cos = sin*dc+cos*ds, cos*dc-sin*ds
				}
			}
			c32, s32 := float32(cos), float32(sin)
			x0 := cx + outerR*c32
			y0 := cy + outerR*s32
			vs = append(vs, ggfx.Vertex{
				DstX:   x0,
				DstY:   y0,
				SrcX:   1,
				SrcY:   1,
				ColorR: crf,
				ColorG: cgf,
				ColorB: cbf,
				ColorA: caf,
			})
			x1 := cx + innerR*c32
			y1 := cy + innerR*s32
			vs = append(vs, ggfx.Vertex{
				DstX:   x1,
				DstY:   y1,
				SrcX:   1,
				SrcY:   1,
				ColorR: crf,
				ColorG: cgf,
				ColorB: cbf,
				ColorA: caf,
			})
			idx := uint32(2 * i)
			is = append(is, idx, idx+1, (idx+2)%total, idx+1, (idx+2)%total, (idx+3)%total)
		}
		op := &ggfx.DrawTrianglesOptions{}
		op.ColorScaleMode = ggfx.ColorScaleModePremultipliedAlpha
		dst.DrawTriangles(vs, is, whiteSubImage(), op)
		return vs, is
	})
}

// StrokePath strokes the specified path with the specified options.
func StrokePath(dst *ggfx.Image, path *Path, strokeOptions *StrokeOptions, drawPathOptions *DrawPathOptions) {
	if strokeOptions == nil {
		strokeOptions = &StrokeOptions{}
	}
	op := &AddStrokeOptions{}
	op.StrokeOptions = *strokeOptions
	fillPath(dst, path, op, nil, drawPathOptions)
}
