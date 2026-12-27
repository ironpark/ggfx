// Copyright 2025 The Ebitengine Authors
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
	"fmt"
	"image"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/bridge"
	"github.com/ironpark/ggfx/internal/pool"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
)

// FillRule is the rule whether an overlapped region is rendered or not.
//
// The number of overlaps is counted with a limited precision, so a region with too many
// overlapping triangles can be rendered incorrectly.
type FillRule int

const (
	// FillRuleNonZero means that triangles are rendered based on the non-zero rule.
	// If and only if the number of overlaps is not 0, the region is rendered.
	FillRuleNonZero FillRule = iota

	// FillRuleEvenOdd means that triangles are rendered based on the even-odd rule.
	// If and only if the number of overlaps is odd, the region is rendered.
	FillRuleEvenOdd
)

var (
	theFillPathsStatesPool = pool.Pool[*fillPathsState]{
		New: func() *fillPathsState {
			return &fillPathsState{}
		},
	}
	theFillPathM sync.Mutex
)

// FillOptions is options to fill a path.
type FillOptions struct {
	// FillRule is the rule whether an overlapped region is rendered or not.
	// The default (zero) value is FillRuleNonZero.
	FillRule FillRule
}

// DrawPathOptions is options to draw a path.
type DrawPathOptions struct {
	// AntiAlias is whether the path is drawn with anti-aliasing.
	// The default (zero) value is false.
	AntiAlias bool

	// ColorScale is the color scale to apply to the path.
	// The default (zero) value is identity, which is (1, 1, 1, 1) (white).
	ColorScale ggfx.ColorScale

	// Blend is the blend mode to apply to the path.
	// The default (zero) value is ggfx.BlendSourceOver.
	Blend ggfx.Blend
}

// FillPath fills the specified path with the specified options.
func FillPath(dst *ggfx.Image, path *Path, fillOptions *FillOptions, drawPathOptions *DrawPathOptions) {
	fillPath(dst, path, nil, fillOptions, drawPathOptions)
}

// pathHasValidOps reports whether p has at least one valid sub-path with drawing operations.
func pathHasValidOps(p *Path) bool {
	for i := range p.subPaths {
		if p.subPaths[i].isValid() && len(p.subPaths[i].ops) > 0 {
			return true
		}
	}
	return false
}

// fillPath fills path, or its stroke if stroke is not nil. The stroke is built in the batch's own
// path rather than built elsewhere and copied.
func fillPath(dst *ggfx.Image, path *Path, stroke *AddStrokeOptions, fillOptions *FillOptions, drawPathOptions *DrawPathOptions) {
	if path == nil || (stroke != nil && (!isRegularF32(stroke.Width) || stroke.Width <= 0)) {
		return
	}
	if drawPathOptions == nil {
		drawPathOptions = &DrawPathOptions{}
	}
	if fillOptions == nil {
		fillOptions = &FillOptions{}
	}

	bounds := dst.Bounds()
	if bounds.Empty() || !pathHasValidOps(path) {
		return
	}

	// The pending slot is the original image's, which the paths drawn to sub-images share.
	dst = originalImage(dst)

	theFillPathM.Lock()
	defer theFillPathM.Unlock()

	// The paths pending for dst are in its pending slot, which holds nothing else, so that the
	// image fills them before it is next used, and they go with it if it is not.
	var s *fillPathsState
	if p := imageHooks.Pending(dst); p != nil {
		s = p.(*fillPathsState)
	}
	if s != nil && s.blend != drawPathOptions.Blend {
		// Keep s in dst's pending slot while flushing so concurrent uses wait for all cover draws
		// to be enqueued; s is kept for the next batch on normal completion.
		flushBlendSwitch(dst, s)
	}
	if s == nil {
		s = theFillPathsStatesPool.Get()
		imageHooks.SetPending(dst, s)
	}
	s.blend = drawPathOptions.Blend
	s.addPath(path, stroke, bounds, drawPathOptions.ColorScale, drawPathOptions.AntiAlias, fillOptions.FillRule)
}

func flushBlendSwitch(dst *ggfx.Image, s *fillPathsState) {
	ok := false
	defer func() {
		if !ok {
			imageHooks.ClearPending(dst)
			s.reset()
			theFillPathsStatesPool.Put(s)
		}
	}()
	s.fillPaths(dst)
	s.reset()
	ok = true
}

// FlushPending fills the paths pending for dst, before dst is used. A use of dst on another
// goroutine may have filled them already while this one waited for theFillPathM, and f may even
// be back from the pool with another destination's paths: f fills only if it is still dst's.
func (f *fillPathsState) FlushPending(dst *ggfx.Image) {
	theFillPathM.Lock()
	defer theFillPathM.Unlock()

	if p := imageHooks.Pending(dst); p == nil || p.(*fillPathsState) != f {
		return
	}
	defer func() {
		imageHooks.ClearPending(dst)
		f.reset()
		theFillPathsStatesPool.Put(f)
	}()
	f.fillPaths(dst)
}

// SkipFlushPending reports whether img is the private cover-draw sub-image currently being drawn
// by this flush. Keeping dst's pending slot occupied while skipping only this private target lets
// cover draws execute without deadlocking while concurrent uses of dst or its sub-images block on
// theFillPathM until the flush completes.
func (f *fillPathsState) SkipFlushPending(img *ggfx.Image) bool {
	return img != nil && f.coverTarget.Load() == img
}

// DiscardPending cancels the paths pending for dst without rendering them, returning f to the pool
// if it is still dst's.
func (f *fillPathsState) DiscardPending(dst *ggfx.Image) {
	theFillPathM.Lock()
	defer theFillPathM.Unlock()

	if p := imageHooks.Pending(dst); p == nil || p.(*fillPathsState) != f {
		return
	}
	imageHooks.ClearPending(dst)
	f.reset()
	theFillPathsStatesPool.Put(f)
}

// imageHooks are what vector needs of ggfx.Image that ggfx does not export.
var imageHooks = bridge.Image[*ggfx.Image]()

func originalImage(img *ggfx.Image) *ggfx.Image {
	return imageHooks.Original(img)
}

type offsetAndColor struct {
	offsetX    float32
	offsetY    float32
	colorR     float32
	colorG     float32
	colorB     float32
	colorA     float32
	imageIndex int
}

var (
	offsetAndColorsNonAA = []offsetAndColor{
		{
			offsetX: 0,
			offsetY: 0,
			colorR:  1,
			colorG:  0,
			colorB:  0,
			colorA:  0,
		},
	}

	// https://learn.microsoft.com/en-us/windows/win32/api/d3d11/ne-d3d11-d3d11_standard_multisample_quality_levels
	offsetAndColorsAA = []offsetAndColor{
		{
			offsetX:    1.0 / 16.0,
			offsetY:    -3.0 / 16.0,
			colorR:     1,
			colorG:     0,
			colorB:     0,
			colorA:     0,
			imageIndex: 0,
		},
		{
			offsetX:    -1.0 / 16.0,
			offsetY:    3.0 / 16.0,
			colorR:     0,
			colorG:     1,
			colorB:     0,
			colorA:     0,
			imageIndex: 0,
		},
		{
			offsetX:    5.0 / 16.0,
			offsetY:    1.0 / 16.0,
			colorR:     0,
			colorG:     0,
			colorB:     1,
			colorA:     0,
			imageIndex: 0,
		},
		{
			offsetX:    -3.0 / 16.0,
			offsetY:    -5.0 / 16.0,
			colorR:     0,
			colorG:     0,
			colorB:     0,
			colorA:     1,
			imageIndex: 0,
		},
		{
			offsetX:    -5.0 / 16.0,
			offsetY:    5.0 / 16.0,
			colorR:     1,
			colorG:     0,
			colorB:     0,
			colorA:     0,
			imageIndex: 1,
		},
		{
			offsetX:    -7.0 / 16.0,
			offsetY:    -1.0 / 16.0,
			colorR:     0,
			colorG:     1,
			colorB:     0,
			colorA:     0,
			imageIndex: 1,
		},
		{
			offsetX:    3.0 / 16.0,
			offsetY:    7.0 / 16.0,
			colorR:     0,
			colorG:     0,
			colorB:     1,
			colorA:     0,
			imageIndex: 1,
		},
		{
			offsetX:    7.0 / 16.0,
			offsetY:    -7.0 / 16.0,
			colorR:     0,
			colorG:     0,
			colorB:     0,
			colorA:     1,
			imageIndex: 1,
		},
	}
)

// theAtlas manages the atlas for stencil buffer images.
// theAtlas is a singleton to avoid unnecessary texture allocations.
//
// theAtlas methods are used only at fillPathsState.fillPaths, and should be protected by theFillPathM.
var theAtlas atlas

type fillPathsState struct {
	paths     []*Path
	colors    []ggfx.ColorScale
	bounds    []image.Rectangle
	antialias []bool
	fillRules []FillRule

	// slots are where the stencil buffers of the paths are, and hasQuads whether a path whose
	// buffers are drawn has a curve, for fillPaths.
	slots    []stencilSlot
	hasQuads []bool

	blend ggfx.Blend

	// coverTarget is the private recyclable sub-image currently receiving a cover draw during
	// fillPaths, so SkipFlushPending lets it bypass re-entering FlushPending.
	coverTarget atomic.Pointer[ggfx.Image]
}

func (f *fillPathsState) reset() {
	f.coverTarget.Store(nil)
	for _, p := range f.paths {
		p.Reset()
	}
	f.paths = f.paths[:0]
	f.bounds = f.bounds[:0]
	f.colors = slices.Delete(f.colors, 0, len(f.colors))
	f.antialias = f.antialias[:0]
	f.fillRules = f.fillRules[:0]
}

// addPath adds a copy of path, or its stroke if stroke is not nil.
func (f *fillPathsState) addPath(path *Path, stroke *AddStrokeOptions, bounds image.Rectangle, clr ggfx.ColorScale, antialias bool, fillRule FillRule) {
	if path == nil || (stroke != nil && (!isRegularF32(stroke.Width) || stroke.Width <= 0)) {
		return
	}

	f.paths = slices.Grow(f.paths, 1)[:len(f.paths)+1]
	if f.paths[len(f.paths)-1] == nil {
		f.paths[len(f.paths)-1] = &Path{}
	}
	dst := f.paths[len(f.paths)-1]
	f.bounds = append(f.bounds, bounds)
	f.colors = append(f.colors, clr)
	f.antialias = append(f.antialias, antialias)
	f.fillRules = append(f.fillRules, fillRule)
	if stroke != nil {
		// dst is empty, as reset leaves it.
		dst.AddStroke(path, stroke)
		return
	}
	dst.addSubPaths(len(path.subPaths))
	for i, subPath := range path.subPaths {
		dst.subPaths[i].start = subPath.start
		dst.subPaths[i].closed = subPath.closed
		dst.subPaths[i].invalid = subPath.invalid
		dst.subPaths[i].ops = slices.Grow(dst.subPaths[i].ops, len(subPath.ops))[:len(subPath.ops)]
		copy(dst.subPaths[i].ops, subPath.ops)
	}
}

// fillPaths fills the specified path with the specified color.
//
// fillPaths callers must be protected by theFillPathM.
func (f *fillPathsState) fillPaths(dst *ggfx.Image) {
	if len(f.paths) != len(f.colors) {
		panic("vector: the number of paths and colors must be the same")
	}

	vs := theVertices[:0]
	is := theIndices[:0]
	var maxVs, maxIs int
	defer func() {
		theVertices = shrinkVectorBuf(vs, max(maxVs, len(vs)), &theVerticesUse, minRetainedVectorVertices)
		theIndices = shrinkVectorBuf(is, max(maxIs, len(is)), &theIndicesUse, minRetainedVectorIndices)
		updateFillScratchRetainedLocked()
	}()

	theRenderTarget = dst
	defer func() {
		clear(f.slots)
		theRenderTarget = nil
	}()
	f.placeStencilBuffers(dst.Bounds())

	fillShader, err := ensureStencilBufferShaders()
	if err != nil {
		panic(fmt.Sprintf("vector: failed to create stencil buffer shader: %v", err))
	}
	bezierShader, err := ensureStencilBufferBezierShader()
	if err != nil {
		panic(fmt.Sprintf("vector: failed to create stencil buffer bezier shader: %v", err))
	}

	// First, render the polygons roughly, and second, the bezier curves, to the stencil buffers
	// not drawn yet. The blending is additive, so the order of the triangles does not matter.
	//
	// A contained path's points are in its stencil buffer, and a sample offset moves them less than
	// half a pixel, so its triangles cover no pixel center of another stencil buffer. The bezier
	// triangles' control points may be farther out, but the bezier shader adds zero outside the
	// curve, which is in the path's bounds. So the contained paths on an image are rendered to the
	// whole image in one call, as if each were clipped by its stencil buffer, and leave the buffers
	// cached there before as they were. The other paths are clipped by their stencil buffers' bounds
	// one by one.
	stencilOp := &ggfx.DrawTrianglesShaderOptions{}
	stencilOp.Blend = ggfx.BlendLighter
	images := theStencilImages[:0]
	f.hasQuads = slices.Grow(f.hasQuads[:0], len(f.paths))[:len(f.paths)]
	for i, path := range f.paths {
		s := &f.slots[i]
		f.hasQuads[i] = (s.draw || s.tiled) && path.hasQuadTo()
		if s.draw && !slices.Contains(images, s.img) {
			images = append(images, s.img)
		}
	}
	defer func() {
		clear(images)
		theStencilImages = images[:0]
	}()
	// Render per target stencil image first (fill pass, then bezier pass) to minimize GPU render
	// target switches across multiple stencil images and clipped sub-images.
	for _, img := range images {
		for _, bezier := range []bool{false, true} {
			shader := fillShader
			if bezier {
				shader = bezierShader
			}
			vs, is = vs[:0], is[:0]
			for i, path := range f.paths {
				s := &f.slots[i]
				if !s.draw || s.img != img || !f.batchable(i) || bezier && !f.hasQuads[i] {
					continue
				}
				pp := theRenderingBounds[i].Min
				aa := f.antialias[i]
				oacs := offsetAndColorsNonAA
				if aa {
					oacs = offsetAndColorsAA
				}
				for _, oac := range oacs {
					vs, is = appendStencilTriangles(vs, is, path, oac, pp, s.buffer(aa, oac.imageIndex).Min, bezier)
				}
			}
			if len(vs) > maxVs {
				maxVs = len(vs)
			}
			if len(is) > maxIs {
				maxIs = len(is)
			}
			f.drawTrianglesShader(img, vs, is, shader, stencilOp)
		}

		// The samples of a stencil buffer are in its channels, so they are drawn in one call.
		for i, path := range f.paths {
			s := &f.slots[i]
			if !s.draw || s.img != img || f.batchable(i) {
				continue
			}
			pp := theRenderingBounds[i].Min
			aa := f.antialias[i]
			oacs := offsetAndColorsNonAA
			stencilBuffers := 1
			if aa {
				oacs = offsetAndColorsAA
				stencilBuffers = 2
			}
			for k := range stencilBuffers {
				b := s.buffer(aa, k)
				var stencilBufferImage *ggfx.Image
				for _, bezier := range []bool{false, true} {
					if bezier && !f.hasQuads[i] {
						continue
					}
					shader := fillShader
					if bezier {
						shader = bezierShader
					}
					vs, is = vs[:0], is[:0]
					for _, oac := range oacs {
						if oac.imageIndex == k {
							vs, is = appendStencilTriangles(vs, is, path, oac, pp, b.Min, bezier)
						}
					}
					if len(is) == 0 {
						continue
					}
					if len(vs) > maxVs {
						maxVs = len(vs)
					}
					if len(is) > maxIs {
						maxIs = len(is)
					}
					if stencilBufferImage == nil {
						stencilBufferImage = s.img.RecyclableSubImage(b)
					}
					f.drawTrianglesShader(stencilBufferImage, vs, is, shader, stencilOp)
				}
				if stencilBufferImage != nil {
					stencilBufferImage.Recycle()
				}
			}
		}
	}

	// Render the stencil buffers with the specified colors.
	coverShader, err := ensureStencilBufferCoverShader()
	if err != nil {
		panic(fmt.Sprintf("vector: failed to create stencil buffer cover shader: %v", err))
	}
	coverOp := &ggfx.DrawTrianglesShaderOptions{}
	coverOp.Blend = f.blend

	// Route every cover draw through a private recyclable sub-image of dst so dst's pending slot
	// can stay occupied until all cover draws are enqueued.
	coverDst := dst.RecyclableSubImage(dst.Bounds())
	defer coverDst.Recycle()

	// The paths are drawn in one call while their stencil images fit in the call's sources. The
	// cover shader reads the stencil buffers at absolute positions on the source a vertex names, so
	// the whole images work as the sources: the cache's pages and the atlas's images are unmanaged,
	// so a position on an image is the position on its texture. A path drawn to a sub-image of dst
	// has its quad cut to the sub-image's bounds: the edges are on whole pixels, so the cut quad
	// covers the pixels the sub-image's scissor would let the whole quad cover, with the same
	// values, whatever the blend.
	var sources int
	vs, is = vs[:0], is[:0]
	for i := range f.paths {
		s := &f.slots[i]
		if s.tiled {
			// Flush accumulated cover quads before rendering the tiled path to preserve exact
			// blend ordering between paths.
			if len(is) > 0 {
				if len(vs) > maxVs {
					maxVs = len(vs)
				}
				if len(is) > maxIs {
					maxIs = len(is)
				}
				f.drawCoverTrianglesShader(coverDst, vs, is, coverShader, coverOp)
				vs, is = vs[:0], is[:0]
				coverOp.Images = [len(coverOp.Images)]*ggfx.Image{}
				sources = 0
			}
			vs, is, maxVs, maxIs = f.fillTiledPath(coverDst, i, fillShader, bezierShader, coverShader, stencilOp, vs, is, maxVs, maxIs)
			vs, is = vs[:0], is[:0]
			continue
		}
		atlasImage := s.img
		if atlasImage == nil {
			continue
		}
		aa := f.antialias[i]
		srcRegion := s.buffer(aa, 0)
		var offsetX, offsetY float32
		if aa {
			srcRegion1 := s.buffer(true, 1)
			offsetX = float32(srcRegion1.Min.X - srcRegion.Min.X)
			offsetY = float32(srcRegion1.Min.Y - srcRegion.Min.Y)
		}

		if !disableBatchingForTesting {
			source := slices.Index(coverOp.Images[:sources], atlasImage)
			if source < 0 {
				if sources == len(coverOp.Images) {
					if len(vs) > maxVs {
						maxVs = len(vs)
					}
					if len(is) > maxIs {
						maxIs = len(is)
					}
					f.drawCoverTrianglesShader(coverDst, vs, is, coverShader, coverOp)
					vs, is = vs[:0], is[:0]
					coverOp.Images = [len(coverOp.Images)]*ggfx.Image{}
					sources = 0
				}
				source = sources
				coverOp.Images[source] = atlasImage
				sources++
			}
			vs, is = f.appendCoverQuad(vs, is, dst, i, srcRegion, offsetX, offsetY, source, f.bounds[i])
			continue
		}

		// The reference the batch is tested against: the path alone, cut by a sub-image's scissor.
		op := &ggfx.DrawTrianglesShaderOptions{}
		op.Blend = f.blend
		op.Images[0] = atlasImage.SubImage(srcRegion).(*ggfx.Image)
		vs, is = f.appendCoverQuad(vs[:0], is[:0], dst, i, srcRegion, offsetX, offsetY, 0, dst.Bounds())
		if dst.Bounds() == f.bounds[i] {
			f.drawCoverTrianglesShader(coverDst, vs, is, coverShader, op)
		} else {
			f.drawCoverSubImage(dst, f.bounds[i], vs, is, coverShader, op)
		}
		vs, is = vs[:0], is[:0]
	}
	f.drawCoverTrianglesShader(coverDst, vs, is, coverShader, coverOp)
	noteRenderTarget(dst)
}

func needsTiling(rb image.Rectangle, aa bool, limit int) bool {
	if rb.Empty() {
		return false
	}
	w := rb.Dx()
	if aa {
		w *= 2
	}
	return w > limit || rb.Dy() > limit
}

// placeStencilBuffers places the stencil buffers of the paths: in the stencil cache, and on
// theAtlas for the paths the cache cannot hold, or for all of them while testing without the cache.
// Paths whose stencil buffers exceed maxStencilImageSize are marked tiled and rendered tile-by-tile
// through a transient stencil image during the cover phase.
func (f *fillPathsState) placeStencilBuffers(dstBounds image.Rectangle) {
	now := render.Tick()
	n := len(f.paths)
	thePathCountUse.ObserveNow(n)
	limit := maxStencilImageSize()
	theVisibleBounds, theRenderingBounds, theContained = setRenderingBounds(theVisibleBounds, theRenderingBounds, theContained, dstBounds, f.paths, f.bounds)
	f.slots = slices.Grow(f.slots[:0], n)[:n]
	clear(f.slots)
	for i := range f.slots {
		if needsTiling(theRenderingBounds[i], f.antialias[i], limit) {
			f.slots[i].tiled = true
			theContained[i] = false
		}
	}
	if disableStencilCacheForTesting {
		for i := range f.slots {
			if !f.slots[i].tiled {
				f.slots[i].transient = true
			}
		}
	} else {
		theStencilCache.place(now, f.paths, theRenderingBounds, f.antialias, f.slots)
	}
	theAtlas.layout(now, dstBounds, theRenderingBounds, f.antialias, f.slots)
	for i := range f.slots {
		s := &f.slots[i]
		if !s.transient {
			continue
		}
		img, b, ok := theAtlas.regionAt(i)
		if !ok {
			continue
		}
		s.img, s.region, s.draw = img, b, true
	}
}

// maxRetainedTileStencilBytes is the largest tile stencil image theTileStencil keeps once its
// tiled path is drawn. A larger one, which only a driver allowing images beyond 4096 pixels makes,
// is deallocated after the path rather than held while idle.
const maxRetainedTileStencilBytes = 64 << 20

// theTileStencil is the stencil image fillTiledPath renders tiles through, kept for the next tiled
// path, in this flush or a later one, rather than made and deallocated for every tiled path.
// It is protected by theFillPathM, but its byte count, which StencilBytes reads.
var theTileStencil tileStencil

type tileStencil struct {
	img *ggfx.Image
	// lastUsed is the frame clock's time of the last tiled path drawn with img.
	lastUsed int64
	// bytes is img's size in bytes, or 0.
	bytes atomic.Int64
	// allocations counts the images made, for testing.
	allocations int
}

// acquire returns an image of size for a tiled path's stencil buffers, whose contents are
// undefined. Its size is exactly size, not at least size: the size of a stencil image goes into
// the projection of the draws to it, so a larger one could round a path's edges differently.
func (t *tileStencil) acquire(now int64, size image.Point) *ggfx.Image {
	t.lastUsed = now
	if t.img != nil && t.img.Bounds().Size() == size && !isLost(t.img) {
		return t.img
	}
	t.dispose()
	t.img = ggfx.NewImageWithOptions(image.Rectangle{Max: size}, &ggfx.NewImageOptions{Unmanaged: true})
	t.bytes.Store(4 * int64(size.X) * int64(size.Y))
	t.allocations++
	return t.img
}

// release ends a tiled path's use of the image, deallocating it if it is too large to keep.
func (t *tileStencil) release() {
	if t.bytes.Load() > maxRetainedTileStencilBytes {
		t.dispose()
	}
}

// expire deallocates the image once no tiled path has used it for recent.Window frames.
func (t *tileStencil) expire(now int64) {
	if t.img != nil && now-t.lastUsed >= recent.Window {
		t.dispose()
	}
}

func (t *tileStencil) dispose() {
	if t.img != nil {
		t.img.Deallocate()
		t.img = nil
	}
	t.bytes.Store(0)
}

// fillTiledPath renders path i over half-open integer tiles that each fit within
// maxStencilImageSize, using theTileStencil's image, reused across tiles, paths and flushes.
//
// Winding invariance: the original path's fan and quadratic curve triangles are NEVER clipped or
// re-closed at tile boundaries; they are translated into each tile's coordinate space with their
// original anchors, winding directions, and AA sample phases intact, and hardware-scissored to
// each stencil buffer half.
func (f *fillPathsState) fillTiledPath(
	coverDst *ggfx.Image,
	i int,
	fillShader, bezierShader, coverShader *ggfx.Shader,
	stencilOp *ggfx.DrawTrianglesShaderOptions,
	vs []ggfx.Vertex,
	is []uint32,
	maxVs, maxIs int,
) ([]ggfx.Vertex, []uint32, int, int) {
	path := f.paths[i]
	visBounds := theVisibleBounds[i]
	if visBounds.Empty() {
		return vs, is, maxVs, maxIs
	}
	limit := maxStencilImageSize()
	aa := f.antialias[i]
	tileW := limit
	if aa {
		tileW = max(1, limit/2)
	}
	tileH := max(1, limit)

	maxW := min(tileW, visBounds.Dx())
	maxH := min(tileH, visBounds.Dy())
	stencilW := maxW
	if aa {
		stencilW *= 2
	}
	tileImg := theTileStencil.acquire(render.Tick(), image.Pt(stencilW, maxH))
	defer theTileStencil.release()

	oacs := offsetAndColorsNonAA
	stencilBuffers := 1
	if aa {
		oacs = offsetAndColorsAA
		stencilBuffers = 2
	}
	coverOp := &ggfx.DrawTrianglesShaderOptions{}
	coverOp.Blend = f.blend
	coverOp.Images[0] = tileImg

	hasQuads := f.hasQuads[i]
	for y := visBounds.Min.Y; y < visBounds.Max.Y; y += tileH {
		y1 := min(y+tileH, visBounds.Max.Y)
		bufH := y1 - y
		for x := visBounds.Min.X; x < visBounds.Max.X; x += tileW {
			x1 := min(x+tileW, visBounds.Max.X)
			bufW := x1 - x
			tile := image.Rect(x, y, x1, y1)

			regionW := bufW
			if aa {
				regionW *= 2
			}
			region := image.Rect(0, 0, regionW, bufH)
			// The image holds an earlier tile's or path's stencil buffers.
			clearSub := tileImg.RecyclableSubImage(region)
			clearStencilImage(clearSub)
			clearSub.Recycle()

			for k := range stencilBuffers {
				b := stencilBuffer(region, aa, k)
				var stencilBufferImage *ggfx.Image
				for _, bezier := range []bool{false, true} {
					if bezier && !hasQuads {
						continue
					}
					shader := fillShader
					if bezier {
						shader = bezierShader
					}
					vs, is = vs[:0], is[:0]
					for _, oac := range oacs {
						if oac.imageIndex == k {
							vs, is = appendStencilTrianglesForTile(vs, is, path, oac, tile.Min, b.Min, tile, bezier)
						}
					}
					if len(is) == 0 {
						continue
					}
					if len(vs) > maxVs {
						maxVs = len(vs)
					}
					if len(is) > maxIs {
						maxIs = len(is)
					}
					if stencilBufferImage == nil {
						stencilBufferImage = tileImg.RecyclableSubImage(b)
					}
					f.drawTrianglesShader(stencilBufferImage, vs, is, shader, stencilOp)
				}
				if stencilBufferImage != nil {
					stencilBufferImage.Recycle()
				}
			}

			srcRegion := stencilBuffer(region, aa, 0)
			var offsetX float32
			if aa {
				offsetX = float32(bufW)
			}
			vs, is = f.appendCoverQuadForRect(vs[:0], is[:0], i, tile, srcRegion, offsetX, 0, 0)
			if len(vs) > maxVs {
				maxVs = len(vs)
			}
			if len(is) > maxIs {
				maxIs = len(is)
			}
			f.drawCoverTrianglesShader(coverDst, vs, is, coverShader, coverOp)
		}
	}
	return vs, is, maxVs, maxIs
}

const (
	minRetainedVectorVertices = 4096
	minRetainedVectorIndices  = 8192
	minRetainedPathScratch    = 256
)

// theVertices and theIndices are the buffers fillPaths reuses. A batch holds the triangles of all the
// paths, so the buffers are shared by all the states rather than grown again for each state taken
// from the pool. They are protected by theFillPathM.
var (
	theVertices    []ggfx.Vertex
	theIndices     []uint32
	theVerticesUse recent.Peak
	theIndicesUse  recent.Peak
	// theStencilImages are the images a flush draws stencil buffers to.
	theStencilImages []*ggfx.Image
	// theVisibleBounds are the exact unrounded visible bounds of the paths, theRenderingBounds
	// are the 16px-rounded rendering bounds of the paths of a flush, and theContained whether
	// each path lies in them.
	theVisibleBounds   []image.Rectangle
	theRenderingBounds []image.Rectangle
	theContained       []bool
	thePathCountUse    recent.Peak

	// theFillScratchRetained reports whether any fillPaths global scratch slice currently holds
	// backing capacity, readable without theFillPathM so sweepStencils can shrink CPU scratch on
	// idle even when StencilBytes() == 0.
	theFillScratchRetained atomic.Bool
)

func updateFillScratchRetainedLocked() {
	theFillScratchRetained.Store(
		cap(theVertices) > 0 ||
			cap(theIndices) > 0 ||
			cap(theVisibleBounds) > 0 ||
			cap(theRenderingBounds) > 0 ||
			cap(theContained) > 0 ||
			cap(theStencilImages) > 0,
	)
}

func shrinkIdleVectorBuf[T any](s []T, now int64, use *recent.Peak, minRetained int) []T {
	use.AdvanceTo(now)
	peak := use.Max()
	if peak == 0 || cap(s) > recent.ShrinkFactor*max(peak, minRetained) {
		return nil
	}
	return s[:0]
}

// shrinkFillScratchLocked shrinks or releases global fillPaths CPU scratch slices whose recent
// usage peak has aged out. Caller must hold theFillPathM.
func shrinkFillScratchLocked(now int64) {
	theVertices = shrinkIdleVectorBuf(theVertices, now, &theVerticesUse, minRetainedVectorVertices)
	theIndices = shrinkIdleVectorBuf(theIndices, now, &theIndicesUse, minRetainedVectorIndices)

	thePathCountUse.AdvanceTo(now)
	pathPeak := thePathCountUse.Max()
	if pathPeak == 0 {
		theVisibleBounds = nil
		theRenderingBounds = nil
		theContained = nil
		theStencilImages = nil
	} else {
		limit := recent.ShrinkFactor * max(pathPeak, minRetainedPathScratch)
		if cap(theVisibleBounds) > limit {
			theVisibleBounds = nil
		}
		if cap(theRenderingBounds) > limit {
			theRenderingBounds = nil
		}
		if cap(theContained) > limit {
			theContained = nil
		}
		if cap(theStencilImages) > limit {
			theStencilImages = nil
		}
	}
	updateFillScratchRetainedLocked()
}

func shrinkVectorBuf[T any](s []T, used int, use *recent.Peak, minRetained int) []T {
	use.ObserveNow(used)
	limit := max(use.Max(), minRetained)
	if cap(s) > recent.ShrinkFactor*limit {
		return nil
	}
	return s[:0]
}

// disableBatchingForTesting makes fillPaths draw every path one by one, as it does a clipped path.
var disableBatchingForTesting bool

// theDrawCallCountForTesting counts the draw calls fillPaths makes. It is protected by theFillPathM.
var theDrawCallCountForTesting int

// batchable reports whether path i can be rendered to the whole atlas image with other paths.
func (f *fillPathsState) batchable(i int) bool {
	return theContained[i] && !disableBatchingForTesting
}

// drawTrianglesShader draws the triangles to dst, if any.
func (f *fillPathsState) drawTrianglesShader(dst *ggfx.Image, vs []ggfx.Vertex, is []uint32, shader *ggfx.Shader, op *ggfx.DrawTrianglesShaderOptions) {
	if len(is) == 0 {
		return
	}
	theDrawCallCountForTesting++
	noteRenderTarget(dst)
	dst.DrawTrianglesShader(vs, is, shader, op)
}

// drawCoverTrianglesShader draws cover triangles to a private recyclable sub-image of the
// destination while keeping the destination's pending slot occupied so concurrent uses wait
// for the flush to finish.
func (f *fillPathsState) drawCoverTrianglesShader(dst *ggfx.Image, vs []ggfx.Vertex, is []uint32, shader *ggfx.Shader, op *ggfx.DrawTrianglesShaderOptions) {
	if len(is) == 0 {
		return
	}
	f.coverTarget.Store(dst)
	defer f.coverTarget.Store(nil)
	f.drawTrianglesShader(dst, vs, is, shader, op)
}

func (f *fillPathsState) drawCoverSubImage(dst *ggfx.Image, bounds image.Rectangle, vs []ggfx.Vertex, is []uint32, shader *ggfx.Shader, op *ggfx.DrawTrianglesShaderOptions) {
	dst2 := dst.RecyclableSubImage(bounds)
	defer dst2.Recycle()
	f.drawCoverTrianglesShader(dst2, vs, is, shader, op)
}

// theRenderTarget is the image fillPaths last drew to, and theRenderTargetSwitchCountForTesting
// counts how many times it changed, from the destination, which the draw making fillPaths run is
// to, back to it. theRenderTarget is nil out of fillPaths, so as not to keep an image alive. They
// are protected by theFillPathM.
var (
	theRenderTarget                      *ggfx.Image
	theRenderTargetSwitchCountForTesting int
)

// clearStencilImage clears img, a stencil image or a sub-image of one. Every clear and draw of
// fillPaths goes through it or drawTrianglesShader, which note the render target.
func clearStencilImage(img *ggfx.Image) {
	noteRenderTarget(img)
	img.Clear()
}

// noteRenderTarget notes a draw of fillPaths to img, or to the image it is a sub-image of, for
// testing.
func noteRenderTarget(img *ggfx.Image) {
	if theRenderTarget == nil {
		return
	}
	if img = originalImage(img); img != theRenderTarget {
		theRenderTargetSwitchCountForTesting++
		theRenderTarget = img
	}
}

// hasQuadTo reports whether p has a quadratic curve, without which the bezier pass draws nothing.
func (p *Path) hasQuadTo() bool {
	for i := range p.subPaths {
		for _, op := range p.subPaths[i].ops {
			if op.typ == opTypeQuadTo {
				return true
			}
		}
	}
	return false
}

// appendStencilTriangles appends the triangles of path for the sample oac, moved from the path's
// rendering position pp to the stencil buffer's position origin. If bezier is false, they are the
// triangles that fill the polygons of path roughly. If bezier is true, they are the triangles of
// the bezier curves for the Loop-Blinn algorithm.
//
// A vertex is computed from the point's offset from pp, the stencil cache's key, so the vertices
// of the paths with the same key are the same wherever the paths are.
func appendStencilTriangles(vs []ggfx.Vertex, is []uint32, path *Path, oac offsetAndColor, pp, origin image.Point, bezier bool) ([]ggfx.Vertex, []uint32) {
	px, py := float32(pp.X), float32(pp.Y)
	ox, oy := float32(origin.X), float32(origin.Y)
	vertex := func(p point) ggfx.Vertex {
		return ggfx.Vertex{
			DstX:   (p.x - px) + oac.offsetX + ox,
			DstY:   (p.y - py) + oac.offsetY + oy,
			ColorR: oac.colorR,
			ColorG: oac.colorG,
			ColorB: oac.colorB,
			ColorA: oac.colorA,
		}
	}

	for i := range path.subPaths {
		subPath := &path.subPaths[i]
		if !subPath.isValid() {
			continue
		}

		cur := subPath.start
		if bezier {
			for _, op := range subPath.ops {
				switch op.typ {
				case opTypeLineTo:
					cur = op.p1
				case opTypeQuadTo:
					idx := uint32(len(vs))
					v0, v1, v2 := vertex(cur), vertex(op.p1), vertex(op.p2)
					// u and v for the Loop-Blinn algorithm.
					v1.Custom0 = 0.5
					v2.Custom0, v2.Custom1 = 1, 1
					vs = append(vs, v0, v1, v2)
					is = append(is, idx, idx+1, idx+2)
					cur = op.p2
				}
			}
			continue
		}

		// A fan of triangles from an origin point to each segment. Any origin works in theory. The
		// sub-path's start point is close to the other points, which keeps the triangles' overlaps
		// small, and it is one of the points, so the triangles of the segments touching it, the
		// first one and the closing one, have no area and are left out. Each point is one vertex,
		// shared by the triangles of the segments it ends and starts.
		// TODO: Use a better position like the center of the sub-path.
		if len(subPath.ops) < 2 {
			continue
		}
		originIdx := uint32(len(vs))
		vs = append(vs, vertex(cur))
		for k := range subPath.ops {
			vs = append(vs, vertex(subPath.endAtOp(k)))
			if k > 0 {
				// The winding is the same as the segment's, (cur, origin, next), which the
				// stencil shader counts by.
				idx := originIdx + uint32(k)
				is = append(is, idx, originIdx, idx+1)
			}
		}
	}
	return vs, is
}

// triMayOverlapTile reports whether the triangle (a, b, c), conservatively expanded by 1px to
// account for AA sample offsets (at most 7/16 px) and float rounding, overlaps tile.
func triMayOverlapTile(a, b, c point, tile image.Rectangle) bool {
	minX := float64(min(a.x, b.x, c.x))
	maxX := float64(max(a.x, b.x, c.x))
	minY := float64(min(a.y, b.y, c.y))
	maxY := float64(max(a.y, b.y, c.y))
	return maxX >= float64(tile.Min.X)-1 &&
		minX <= float64(tile.Max.X)+1 &&
		maxY >= float64(tile.Min.Y)-1 &&
		minY <= float64(tile.Max.Y)+1
}

// appendStencilTrianglesForTile appends the original fan or quadratic curve triangles of path for
// sample oac, translated from tile origin pp to stencil buffer origin, preserving original anchors
// and winding directions. Triangles whose sample-expanded AABB is disjoint from tile are skipped.
func appendStencilTrianglesForTile(vs []ggfx.Vertex, is []uint32, path *Path, oac offsetAndColor, pp, origin image.Point, tile image.Rectangle, bezier bool) ([]ggfx.Vertex, []uint32) {
	px, py := float32(pp.X), float32(pp.Y)
	ox, oy := float32(origin.X), float32(origin.Y)
	vertex := func(p point) ggfx.Vertex {
		return ggfx.Vertex{
			DstX:   (p.x - px) + oac.offsetX + ox,
			DstY:   (p.y - py) + oac.offsetY + oy,
			ColorR: oac.colorR,
			ColorG: oac.colorG,
			ColorB: oac.colorB,
			ColorA: oac.colorA,
		}
	}

	for i := range path.subPaths {
		subPath := &path.subPaths[i]
		if !subPath.isValid() {
			continue
		}

		cur := subPath.start
		if bezier {
			for _, op := range subPath.ops {
				switch op.typ {
				case opTypeLineTo:
					cur = op.p1
				case opTypeQuadTo:
					if triMayOverlapTile(cur, op.p1, op.p2, tile) {
						idx := uint32(len(vs))
						v0, v1, v2 := vertex(cur), vertex(op.p1), vertex(op.p2)
						v1.Custom0 = 0.5
						v2.Custom0, v2.Custom1 = 1, 1
						vs = append(vs, v0, v1, v2)
						is = append(is, idx, idx+1, idx+2)
					}
					cur = op.p2
				}
			}
			continue
		}

		if len(subPath.ops) < 2 {
			continue
		}
		anchor := subPath.start
		prev := subPath.endAtOp(0)
		for k := 1; k < len(subPath.ops); k++ {
			next := subPath.endAtOp(k)
			if triMayOverlapTile(prev, anchor, next, tile) {
				idx := uint32(len(vs))
				// Same winding order (prev, anchor, next) as appendStencilTriangles.
				vs = append(vs, vertex(prev), vertex(anchor), vertex(next))
				is = append(is, idx, idx+1, idx+2)
			}
			prev = next
		}
	}
	return vs, is
}

// appendCoverQuad appends the quad that renders the stencil buffer of path i, at srcRegion on its
// stencil image, to dst with the path's color, cut to clip. (offsetX, offsetY) is the offset to the
// second stencil buffer for antialiasing, and source the index of the stencil image in the draw's
// images.
func (f *fillPathsState) appendCoverQuad(vs []ggfx.Vertex, is []uint32, dst *ggfx.Image, i int, srcRegion image.Rectangle, offsetX, offsetY float32, source int, clip image.Rectangle) ([]ggfx.Vertex, []uint32) {
	pp := theRenderingBounds[i].Min
	dstOffsetX := max(0, dst.Bounds().Min.X-pp.X)
	dstOffsetY := max(0, dst.Bounds().Min.Y-pp.Y)
	d := image.Rectangle{Min: pp.Add(image.Pt(dstOffsetX, dstOffsetY))}
	d.Max = d.Min.Add(srcRegion.Size())
	c := d.Intersect(clip).Intersect(theVisibleBounds[i])
	if c.Empty() {
		return vs, is
	}
	// The source moves with the cut edges, so that every pixel samples what it did.
	s := image.Rectangle{Min: srcRegion.Min.Add(c.Min.Sub(d.Min)), Max: srcRegion.Max.Sub(d.Max.Sub(c.Max))}
	return f.appendCoverQuadForRect(vs, is, i, c, s, offsetX, offsetY, source)
}

func (f *fillPathsState) appendCoverQuadForRect(vs []ggfx.Vertex, is []uint32, i int, c, s image.Rectangle, offsetX, offsetY float32, source int) ([]ggfx.Vertex, []uint32) {
	clr := f.colors[i]
	var mode float32
	if f.fillRules[i] == FillRuleEvenOdd {
		mode += 1
	}
	if f.antialias[i] {
		mode += 2
	}
	vertex := func(dx, dy int, sx, sy int) ggfx.Vertex {
		return ggfx.Vertex{
			DstX:    float32(dx),
			DstY:    float32(dy),
			SrcX:    float32(sx),
			SrcY:    float32(sy),
			ColorR:  clr.R(),
			ColorG:  clr.G(),
			ColorB:  clr.B(),
			ColorA:  clr.A(),
			Custom0: offsetX,
			Custom1: offsetY,
			Custom2: float32(source),
			Custom3: mode,
		}
	}
	idx := uint32(len(vs))
	vs = append(vs,
		vertex(c.Min.X, c.Min.Y, s.Min.X, s.Min.Y),
		vertex(c.Max.X, c.Min.Y, s.Max.X, s.Min.Y),
		vertex(c.Min.X, c.Max.Y, s.Min.X, s.Max.Y),
		vertex(c.Max.X, c.Max.Y, s.Max.X, s.Max.Y))
	is = append(is, idx, idx+1, idx+2, idx+1, idx+2, idx+3)
	return vs, is
}

// StencilBytes reports the size in bytes of the GPU images FillPath and the other fills keep as
// stencil buffers. They are sized to what the fills of the last 60 to 120 frames needed.
func StencilBytes() int64 {
	return theAtlas.bytes.Load() + theStencilCache.bytes.Load() + theTileStencil.bytes.Load()
}
