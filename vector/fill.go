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
	"math"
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

// normalizeBlend resolves BlendFactorDefault to its effective source/destination factors so that
// equivalent blends (such as ggfx.Blend{} and ggfx.BlendSourceOver) share a single batch.
func normalizeBlend(b ggfx.Blend) ggfx.Blend {
	if b.BlendFactorSourceRGB == ggfx.BlendFactorDefault {
		b.BlendFactorSourceRGB = ggfx.BlendFactorOne
	}
	if b.BlendFactorSourceAlpha == ggfx.BlendFactorDefault {
		b.BlendFactorSourceAlpha = ggfx.BlendFactorOne
	}
	if b.BlendFactorDestinationRGB == ggfx.BlendFactorDefault {
		b.BlendFactorDestinationRGB = ggfx.BlendFactorOneMinusSourceAlpha
	}
	if b.BlendFactorDestinationAlpha == ggfx.BlendFactorDefault {
		b.BlendFactorDestinationAlpha = ggfx.BlendFactorOneMinusSourceAlpha
	}
	return b
}

func blendChannelPreservesDstOnZeroSrc(op ggfx.BlendOperation, dstFactor ggfx.BlendFactor) bool {
	switch op {
	case ggfx.BlendOperationMax:
		return true
	case ggfx.BlendOperationAdd, ggfx.BlendOperationReverseSubtract:
		switch dstFactor {
		case ggfx.BlendFactorDefault, ggfx.BlendFactorOne, ggfx.BlendFactorOneMinusSourceColor, ggfx.BlendFactorOneMinusSourceAlpha:
			return true
		}
	}
	return false
}

// blendPreservesDstOnZeroSrc reports whether blending a transparent zero source (0, 0, 0, 0)
// leaves every destination pixel unchanged.
func blendPreservesDstOnZeroSrc(b ggfx.Blend) bool {
	return blendChannelPreservesDstOnZeroSrc(b.BlendOperationRGB, b.BlendFactorDestinationRGB) &&
		blendChannelPreservesDstOnZeroSrc(b.BlendOperationAlpha, b.BlendFactorDestinationAlpha)
}

// fillPath fills path, or its stroke if stroke is not nil. Strokes are copied as source paths and
// tessellated lazily on stencil cache miss in placeStencilBuffers.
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

	blend := normalizeBlend(drawPathOptions.Blend)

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
	if s != nil && s.blend != blend {
		// Keep s in dst's pending slot while flushing so concurrent uses wait for all cover draws
		// to be enqueued; s is kept for the next batch on normal completion.
		flushBlendSwitch(dst, s)
	}
	if s == nil {
		s = theFillPathsStatesPool.Get()
		imageHooks.SetPending(dst, s)
	}
	s.blend = blend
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
	hasStroke []bool
	strokes   []AddStrokeOptions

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
	f.hasStroke = f.hasStroke[:0]
	f.strokes = f.strokes[:0]
}

// addPath adds a copy of path, recording stroke options for deferred tessellation if stroke is not nil.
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
		f.hasStroke = append(f.hasStroke, true)
		f.strokes = append(f.strokes, *stroke)
	} else {
		f.hasStroke = append(f.hasStroke, false)
		f.strokes = append(f.strokes, AddStrokeOptions{})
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
	groups := theStencilGroups[:0]
	pathNext := slices.Grow(thePathNext[:0], len(f.paths))[:len(f.paths)]
	f.hasQuads = slices.Grow(f.hasQuads[:0], len(f.paths))[:len(f.paths)]
	for i, path := range f.paths {
		s := &f.slots[i]
		hasQuads := (s.draw || s.tiled) && path.hasQuadTo()
		f.hasQuads[i] = hasQuads
		if !s.draw {
			continue
		}
		pathNext[i] = -1
		gIdx := -1
		for k := range groups {
			if groups[k].img == s.img {
				gIdx = k
				break
			}
		}
		if gIdx < 0 {
			gIdx = len(groups)
			groups = append(groups, stencilImageGroup{
				img:  s.img,
				head: i,
				tail: i,
			})
		} else {
			pathNext[groups[gIdx].tail] = i
			groups[gIdx].tail = i
		}
		g := &groups[gIdx]
		if f.batchable(i) {
			g.hasBatchableFill = true
			if hasQuads {
				g.hasBatchableQuad = true
			}
		} else {
			g.hasUnbatchable = true
		}
	}
	defer func() {
		clear(groups)
		theStencilGroups = groups[:0]
		thePathNext = pathNext[:0]
	}()
	// Render per target stencil image first (fill pass, then bezier pass) to minimize GPU render
	// target switches across multiple stencil images and clipped sub-images.
	for k := range groups {
		g := &groups[k]
		if g.hasBatchableFill {
			vs, is = vs[:0], is[:0]
			for i := g.head; i >= 0; i = pathNext[i] {
				if !f.batchable(i) {
					continue
				}
				s := &f.slots[i]
				pp := theStencilOrigins[i]
				if f.antialias[i] {
					vs, is = appendStencilTrianglesAA(vs, is, f.paths[i], pp, s.buffer(true, 0).Min, s.buffer(true, 1).Min, false)
				} else {
					vs, is = appendStencilTrianglesBatch(vs, is, f.paths[i], offsetAndColorsNonAA, pp, s.buffer(false, 0).Min, false)
				}
			}
			if len(vs) > maxVs {
				maxVs = len(vs)
			}
			if len(is) > maxIs {
				maxIs = len(is)
			}
			f.drawTrianglesShader(g.img, vs, is, fillShader, stencilOp)
		}
		if g.hasBatchableQuad {
			vs, is = vs[:0], is[:0]
			for i := g.head; i >= 0; i = pathNext[i] {
				if !f.batchable(i) || !f.hasQuads[i] {
					continue
				}
				s := &f.slots[i]
				pp := theStencilOrigins[i]
				if f.antialias[i] {
					vs, is = appendStencilTrianglesAA(vs, is, f.paths[i], pp, s.buffer(true, 0).Min, s.buffer(true, 1).Min, true)
				} else {
					vs, is = appendStencilTrianglesBatch(vs, is, f.paths[i], offsetAndColorsNonAA, pp, s.buffer(false, 0).Min, true)
				}
			}
			if len(vs) > maxVs {
				maxVs = len(vs)
			}
			if len(is) > maxIs {
				maxIs = len(is)
			}
			f.drawTrianglesShader(g.img, vs, is, bezierShader, stencilOp)
		}

		// The samples of a stencil buffer are in its channels, so they are drawn in one call.
		if g.hasUnbatchable {
			for i := g.head; i >= 0; i = pathNext[i] {
				if f.batchable(i) {
					continue
				}
				s := &f.slots[i]
				path := f.paths[i]
				pp := theStencilOrigins[i]
				aa := f.antialias[i]
				stencilBuffers := 1
				if aa {
					stencilBuffers = 2
				}
				for bufIdx := range stencilBuffers {
					b := s.buffer(aa, bufIdx)
					oacs := offsetAndColorsNonAA
					if aa {
						oacs = offsetAndColorsAA[bufIdx*4 : bufIdx*4+4]
					}
					var stencilBufferImage *ggfx.Image
					for _, bezier := range [2]bool{false, true} {
						if bezier && !f.hasQuads[i] {
							continue
						}
						shader := fillShader
						if bezier {
							shader = bezierShader
						}
						vs, is = appendStencilTrianglesBatch(vs[:0], is[:0], path, oacs, pp, b.Min, bezier)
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

func renderingBoundsForVisible(b image.Rectangle) image.Rectangle {
	return image.Rectangle{
		Min: b.Min,
		Max: b.Min.Add(image.Pt(roundUp16(b.Dx()), roundUp16(b.Dy()))),
	}
}

func pathBoundsForTarget(p *Path, clipBounds image.Rectangle) (visB, rb image.Rectangle, contained bool) {
	pb := p.Bounds()
	visB = pb.Intersect(clipBounds)
	contained = !visB.Empty() && visB == pb
	rb = renderingBoundsForVisible(visB)
	return visB, rb, contained
}

func (f *fillPathsState) materializeStrokeWorld(i int) {
	theStrokeScratchPath.Reset()
	theStrokeScratchPath.AddStroke(f.paths[i], &f.strokes[i])
	theStrokeTessellationCountForTesting++
	observeStrokeScratch(f.paths[i])
	observeStrokeScratch(&theStrokeScratchPath)
	*f.paths[i], theStrokeScratchPath = theStrokeScratchPath, *f.paths[i]
	theStrokeScratchPath.Reset()
}

// materializeStrokeRel shifts the valid non-empty sub-paths of f.paths[i] by -origin (matching
// appendStrokeStencilKey bit-for-bit), strokes the origin-normalized copy, and swaps the result
// into f.paths[i].
func (f *fillPathsState) materializeStrokeRel(i int, origin image.Point) {
	src := f.paths[i]
	theStrokeNormScratchPath.Reset()
	ox, oy := float32(origin.X), float32(origin.Y)
	for j := range src.subPaths {
		sp := &src.subPaths[j]
		if !sp.isValid() || len(sp.ops) == 0 {
			continue
		}
		theStrokeNormScratchPath.addSubPaths(1)
		dstSP := &theStrokeNormScratchPath.subPaths[len(theStrokeNormScratchPath.subPaths)-1]
		dstSP.start = point{x: sp.start.x - ox, y: sp.start.y - oy}
		dstSP.closed = sp.closed
		dstSP.ops = slices.Grow(dstSP.ops[:0], len(sp.ops))[:len(sp.ops)]
		for k, o := range sp.ops {
			switch o.typ {
			case opTypeLineTo:
				dstSP.ops[k] = op{
					typ: opTypeLineTo,
					p1:  point{x: o.p1.x - ox, y: o.p1.y - oy},
				}
			case opTypeQuadTo:
				dstSP.ops[k] = op{
					typ: opTypeQuadTo,
					p1:  point{x: o.p1.x - ox, y: o.p1.y - oy},
					p2:  point{x: o.p2.x - ox, y: o.p2.y - oy},
				}
			}
		}
		dstSP.updateValidity()
	}

	theStrokeScratchPath.Reset()
	theStrokeScratchPath.AddStroke(&theStrokeNormScratchPath, &f.strokes[i])
	theStrokeTessellationCountForTesting++
	observeStrokeScratch(&theStrokeNormScratchPath)
	observeStrokeScratch(&theStrokeScratchPath)
	*f.paths[i], theStrokeScratchPath = theStrokeScratchPath, *f.paths[i]
	theStrokeScratchPath.Reset()
	theStrokeNormScratchPath.Reset()
}

// maxExactStrokeOrigin is the largest magnitude for which every integer is exact in float32.
const maxExactStrokeOrigin = 1 << 24

func isSafeStrokeOriginBounds(b image.Rectangle) bool {
	return b.Min.X >= -maxExactStrokeOrigin && b.Min.X <= maxExactStrokeOrigin &&
		b.Min.Y >= -maxExactStrokeOrigin && b.Min.Y <= maxExactStrokeOrigin &&
		b.Max.X >= -maxExactStrokeOrigin && b.Max.X <= maxExactStrokeOrigin &&
		b.Max.Y >= -maxExactStrokeOrigin && b.Max.Y <= maxExactStrokeOrigin
}

func isSafeStrokeClipBounds(b image.Rectangle) bool {
	// Reserve maxExactStrokeOrigin + 16 so subtracting srcB.Min from visB and 16px-rounded rb
	// cannot overflow signed int.
	const margin = maxExactStrokeOrigin + 16
	const minClip = math.MinInt + margin
	const maxClip = math.MaxInt - margin
	return b.Min.X >= minClip && b.Min.X <= maxClip &&
		b.Min.Y >= minClip && b.Min.Y <= maxClip &&
		b.Max.X >= minClip && b.Max.X <= maxClip &&
		b.Max.Y >= minClip && b.Max.Y <= maxClip
}

func addIntSaturating(a, b int) (int, bool) {
	if b > 0 && a > math.MaxInt-b {
		return math.MaxInt, true
	}
	if b < 0 && a < math.MinInt-b {
		return math.MinInt, true
	}
	return a + b, false
}

func addRectPointSaturating(r image.Rectangle, p image.Point) (image.Rectangle, bool) {
	minX, s0 := addIntSaturating(r.Min.X, p.X)
	minY, s1 := addIntSaturating(r.Min.Y, p.Y)
	maxX, s2 := addIntSaturating(r.Max.X, p.X)
	maxY, s3 := addIntSaturating(r.Max.Y, p.Y)
	return image.Rectangle{
		Min: image.Point{X: minX, Y: minY},
		Max: image.Point{X: maxX, Y: maxY},
	}, s0 || s1 || s2 || s3
}

// placeStencilBuffers places the stencil buffers of the paths: in the stencil cache, and on
// theAtlas for the paths the cache cannot hold, or for all of them while testing without the cache.
// Stroked paths probe the stencil cache by source path + StrokeOptions before tessellating, so
// steady-state cache hits skip AddStroke completely. Paths whose stencil buffers exceed
// maxStencilImageSize are marked tiled and rendered tile-by-tile during the cover phase.
func (f *fillPathsState) placeStencilBuffers(dstBounds image.Rectangle) {
	now := render.Tick()
	n := len(f.paths)
	thePathCountUse.ObserveNow(n)
	limit := maxStencilImageSize()
	maxRegionSize := min(stencilMaxRegionSize, limit)

	theVisibleBounds = slices.Grow(theVisibleBounds[:0], n)[:n]
	theRenderingBounds = slices.Grow(theRenderingBounds[:0], n)[:n]
	theStencilOrigins = slices.Grow(theStencilOrigins[:0], n)[:n]
	theContained = slices.Grow(theContained[:0], n)[:n]
	f.slots = slices.Grow(f.slots[:0], n)[:n]
	clear(f.slots)

	useCache := !disableStencilCacheForTesting
	var maxKeyLen int
	if useCache {
		theStencilCache.beginPlace(now)
	}

	for i := range f.paths {
		aa := f.antialias[i]
		clipBounds := f.bounds[i].Intersect(dstBounds)
		if f.hasStroke[i] {
			so := f.strokes[i]
			src := f.paths[i]
			if !clipBounds.Empty() && isSafeStrokeClipBounds(clipBounds) && so.GeoM == (ggfx.GeoM{}) &&
				(so.LineJoin != LineJoinMiter || isRegularF32(so.MiterLimit)) &&
				pathHasValidOps(src) {
				if srcB := src.Bounds(); isSafeStrokeOriginBounds(srcB) {
					var h uint64
					if useCache {
						theStencilCache.key, h = appendStrokeStencilKey(theStencilCache.key[:0], src, srcB.Min, so.StrokeOptions, aa)
						if len(theStencilCache.key) > maxKeyLen {
							maxKeyLen = len(theStencilCache.key)
						}
						if e := theStencilCache.lookup(h, theStencilCache.key); e != nil {
							visB, saturated := addRectPointSaturating(e.relBounds, srcB.Min)
							if !saturated && visB.In(clipBounds) {
								rb := renderingBoundsForVisible(visB)
								if !needsTiling(rb, aa, limit) {
									theVisibleBounds[i] = visB
									theRenderingBounds[i] = rb
									theStencilOrigins[i] = e.relBounds.Min
									theContained[i] = true
									slot := &f.slots[i]
									if redrawStencilCacheForTesting && !slices.ContainsFunc(f.slots[:i], func(s stencilSlot) bool {
										return s.img == e.page.img && s.region == e.region
									}) {
										f.materializeStrokeRel(i, srcB.Min)
										sub := e.page.img.RecyclableSubImage(e.region)
										clearStencilImage(sub)
										sub.Recycle()
										slot.draw = true
									}
									theStencilCache.pinPage(e.page, now)
									slot.img, slot.region = e.page.img, e.region
									continue
								}
							}
						}
					}

					// Stroke cache miss (or cache disabled / clipped / tiled): stroke the
					// origin-normalized copy so coordinates match appendStrokeStencilKey bit-for-bit.
					f.materializeStrokeRel(i, srcB.Min)
					relB := f.paths[i].Bounds()
					if relB.Empty() {
						theVisibleBounds[i] = image.Rectangle{}
						theRenderingBounds[i] = image.Rectangle{}
						theStencilOrigins[i] = image.Point{}
						theContained[i] = false
						continue
					}
					strokedB, saturated := addRectPointSaturating(relB, srcB.Min)
					visB := strokedB.Intersect(clipBounds)
					contained := !visB.Empty() && visB == strokedB && !saturated
					rb := renderingBoundsForVisible(visB)
					theVisibleBounds[i] = visB
					theRenderingBounds[i] = rb
					theStencilOrigins[i] = visB.Min.Sub(srcB.Min)
					theContained[i] = contained
					if rb.Empty() {
						continue
					}
					if needsTiling(rb, aa, limit) {
						f.slots[i].tiled = true
						theContained[i] = false
						continue
					}
					if !useCache {
						f.slots[i].transient = true
						continue
					}
					if contained {
						s := rb.Size()
						if aa {
							s.X *= 2
						}
						slot := &f.slots[i]
						if s.X > maxRegionSize || s.Y > maxRegionSize || pageBytes(s) > stencilMaxRegionBytes {
							slot.transient = true
							continue
						}
						if !theStencilCache.admit(h, now) {
							slot.transient = true
							continue
						}
						e := theStencilCache.alloc(now, s)
						if e == nil {
							slot.transient = true
							continue
						}
						e.key = append(e.key[:0], theStencilCache.key...)
						e.hash = h
						e.relBounds = relB
						theStencilCache.insert(e)
						theStencilCache.pinPage(e.page, now)
						slot.img, slot.region, slot.draw = e.page.img, e.region, true
						continue
					}
					// Clipped stroke: cache under the normal fill key in origin-normalized coords.
					relRB := rb.Sub(srcB.Min)
					if keyLen := theStencilCache.placeOne(now, i, f.paths[i], relRB, aa, maxRegionSize, f.slots); keyLen > maxKeyLen {
						maxKeyLen = keyLen
					}
					continue
				}
			}
			// Eager world-space stroke fallback (non-zero GeoM, non-finite MiterLimit, extreme coords, or empty clip).
			if clipBounds.Empty() {
				theVisibleBounds[i] = image.Rectangle{}
				theRenderingBounds[i] = image.Rectangle{}
				theStencilOrigins[i] = image.Point{}
				theContained[i] = false
				continue
			}
			f.materializeStrokeWorld(i)
		}

		visB, rb, contained := pathBoundsForTarget(f.paths[i], clipBounds)
		theVisibleBounds[i] = visB
		theRenderingBounds[i] = rb
		theStencilOrigins[i] = rb.Min
		theContained[i] = contained
		if rb.Empty() {
			continue
		}
		if needsTiling(rb, aa, limit) {
			f.slots[i].tiled = true
			theContained[i] = false
			continue
		}
		if !useCache {
			f.slots[i].transient = true
			continue
		}
		if keyLen := theStencilCache.placeOne(now, i, f.paths[i], rb, aa, maxRegionSize, f.slots); keyLen > maxKeyLen {
			maxKeyLen = keyLen
		}
	}

	if useCache {
		theStencilCache.endPlace(maxKeyLen)
	}
	theAtlas.layout(now, dstBounds, theRenderingBounds, f.antialias, f.slots)
	for _, ar := range theAtlas.atlasRegions {
		s := &f.slots[ar.pathIndex]
		s.img = theAtlas.atlasImages[ar.imageIndex]
		s.region = ar.imageBounds
		s.draw = true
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
	img      *ggfx.Image
	sizePeak sizePeak
	// lastUsed is the frame clock's time of the last tiled path drawn with img.
	lastUsed int64
	// bytes is img's size in bytes, or 0.
	bytes atomic.Int64
	// allocations counts the images made, for testing.
	allocations int
}

// acquire returns an unmanaged image at least as large as size (bounded by limit) for a tiled
// path's stencil buffers, whose contents are undefined. Like atlas.ensureImages, it tracks recent
// peak dimensions with roundUpAtlasSize so varying tiled path sizes reuse the same image without
// thrashing allocations, while shrinking once large tiled paths age out.
func (t *tileStencil) acquire(now int64, size image.Point, limit int) *ggfx.Image {
	t.lastUsed = now
	t.sizePeak.advanceTo(now)
	t.sizePeak.observe(size)
	peak := t.sizePeak.peak()
	want := image.Point{
		X: min(limit, roundUpAtlasSize(peak.X)),
		Y: min(limit, roundUpAtlasSize(peak.Y)),
	}
	// Do not let roundUpAtlasSize push a retainable size past maxRetainedTileStencilBytes, which
	// would make release() discard the image on every tiled path.
	if pageBytes(size) <= maxRetainedTileStencilBytes && pageBytes(want) > maxRetainedTileStencilBytes {
		if pageBytes(peak) <= maxRetainedTileStencilBytes {
			want = peak
		} else {
			want = size
		}
	}
	if t.img != nil {
		cur := t.img.Bounds().Size()
		switch {
		case isLost(t.img):
		case cur.X > limit || cur.Y > limit:
			// Exceeds the device image size limit.
		case cur.X < size.X || cur.Y < size.Y:
			// Too small. Keep a larger dimension so alternating wide and tall tiled paths settle
			// on an image fitting both, unless that would exceed maxRetainedTileStencilBytes.
			grown := image.Pt(min(limit, max(want.X, cur.X)), min(limit, max(want.Y, cur.Y)))
			if pageBytes(size) > maxRetainedTileStencilBytes || pageBytes(grown) <= maxRetainedTileStencilBytes {
				want = grown
			}
		case int64(cur.X)*int64(cur.Y) > recent.ShrinkFactor*int64(want.X)*int64(want.Y):
			// Far larger than the recent tiled paths needed.
		default:
			return t.img
		}
		t.disposeImage()
	}
	t.img = ggfx.NewImageWithOptions(image.Rectangle{Max: want}, &ggfx.NewImageOptions{Unmanaged: true})
	t.bytes.Store(pageBytes(want))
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

func (t *tileStencil) disposeImage() {
	if t.img != nil {
		t.img.Deallocate()
		t.img = nil
	}
	t.bytes.Store(0)
}

func (t *tileStencil) dispose() {
	t.disposeImage()
	t.sizePeak = sizePeak{}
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
	// pathOrigin is non-zero when path is an origin-normalized stroke; subtracting it maps world
	// tile coordinates into path's coordinate space.
	pathOrigin := visBounds.Min.Sub(theStencilOrigins[i])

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

	var tileImg *ggfx.Image
	defer func() {
		if tileImg != nil {
			theTileStencil.release()
		}
	}()

	oacs0 := offsetAndColorsNonAA
	if aa {
		oacs0 = offsetAndColorsAA[:4]
	}
	coverOp := &ggfx.DrawTrianglesShaderOptions{}
	coverOp.Blend = f.blend
	preservesDst := blendPreservesDstOnZeroSrc(f.blend)
	hasQuads := f.hasQuads[i]

	for y := visBounds.Min.Y; y < visBounds.Max.Y; y += tileH {
		y1 := min(y+tileH, visBounds.Max.Y)
		bufH := y1 - y
		for x := visBounds.Min.X; x < visBounds.Max.X; x += tileW {
			x1 := min(x+tileW, visBounds.Max.X)
			bufW := x1 - x
			tile := image.Rect(x, y, x1, y1)
			localTile := tile.Sub(pathOrigin)

			regionW := bufW
			if aa {
				regionW *= 2
			}
			region := image.Rect(0, 0, regionW, bufH)
			b0 := stencilBuffer(region, aa, 0)

			// Test and emit k=0 triangles BEFORE touching tileImg. triMayOverlapTile is independent
			// of AA sample offsets, so empty k=0 fill + bezier guarantees an empty tile across all buffers.
			vs, is = appendStencilTrianglesForTile(vs[:0], is[:0], path, oacs0, localTile.Min, b0.Min, localTile, false)
			fillEmpty := len(is) == 0
			var bezierDone bool
			if fillEmpty && hasQuads {
				vs, is = appendStencilTrianglesForTile(vs[:0], is[:0], path, oacs0, localTile.Min, b0.Min, localTile, true)
				bezierDone = true
			}
			if len(is) == 0 {
				if !preservesDst {
					f.drawZeroCoverQuad(coverDst, tile)
				}
				continue
			}

			if tileImg == nil {
				tileImg = theTileStencil.acquire(render.Tick(), image.Pt(stencilW, maxH), limit)
				coverOp.Images[0] = tileImg
			}

			// The image holds an earlier tile's or path's stencil buffers.
			clearSub := tileImg.RecyclableSubImage(region)
			clearStencilImage(clearSub)
			clearSub.Recycle()

			hasTileBezier := bezierDone
			{
				stencilBufferImage := tileImg.RecyclableSubImage(b0)
				if !fillEmpty {
					if len(vs) > maxVs {
						maxVs = len(vs)
					}
					if len(is) > maxIs {
						maxIs = len(is)
					}
					f.drawTrianglesShader(stencilBufferImage, vs, is, fillShader, stencilOp)
					if hasQuads {
						vs, is = appendStencilTrianglesForTile(vs[:0], is[:0], path, oacs0, localTile.Min, b0.Min, localTile, true)
						if len(is) > 0 {
							hasTileBezier = true
							if len(vs) > maxVs {
								maxVs = len(vs)
							}
							if len(is) > maxIs {
								maxIs = len(is)
							}
							f.drawTrianglesShader(stencilBufferImage, vs, is, bezierShader, stencilOp)
						}
					}
				} else {
					if len(vs) > maxVs {
						maxVs = len(vs)
					}
					if len(is) > maxIs {
						maxIs = len(is)
					}
					f.drawTrianglesShader(stencilBufferImage, vs, is, bezierShader, stencilOp)
				}
				stencilBufferImage.Recycle()
			}

			if aa {
				b1 := stencilBuffer(region, true, 1)
				oacs1 := offsetAndColorsAA[4:8]
				stencilBufferImage := tileImg.RecyclableSubImage(b1)
				if !fillEmpty {
					vs, is = appendStencilTrianglesForTile(vs[:0], is[:0], path, oacs1, localTile.Min, b1.Min, localTile, false)
					if len(is) > 0 {
						if len(vs) > maxVs {
							maxVs = len(vs)
						}
						if len(is) > maxIs {
							maxIs = len(is)
						}
						f.drawTrianglesShader(stencilBufferImage, vs, is, fillShader, stencilOp)
					}
				}
				if hasTileBezier {
					vs, is = appendStencilTrianglesForTile(vs[:0], is[:0], path, oacs1, localTile.Min, b1.Min, localTile, true)
					if len(is) > 0 {
						if len(vs) > maxVs {
							maxVs = len(vs)
						}
						if len(is) > maxIs {
							maxIs = len(is)
						}
						f.drawTrianglesShader(stencilBufferImage, vs, is, bezierShader, stencilOp)
					}
				}
				stencilBufferImage.Recycle()
			}

			var offsetX float32
			if aa {
				offsetX = float32(bufW)
			}
			vs, is = f.appendCoverQuadForRect(vs[:0], is[:0], i, tile, b0, offsetX, 0, 0)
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
	minRetainedStrokeSubPaths = 16
	minRetainedStrokeOps      = 256
)

type stencilImageGroup struct {
	img              *ggfx.Image
	head             int
	tail             int
	hasBatchableFill bool
	hasBatchableQuad bool
	hasUnbatchable   bool
}

// theVertices and theIndices are the buffers fillPaths reuses. A batch holds the triangles of all the
// paths, so the buffers are shared by all the states rather than grown again for each state taken
// from the pool. They are protected by theFillPathM.
var (
	theVertices    []ggfx.Vertex
	theIndices     []uint32
	theVerticesUse recent.Peak
	theIndicesUse  recent.Peak
	// theStencilGroups and thePathNext group drawable paths per stencil image in path order.
	theStencilGroups []stencilImageGroup
	thePathNext      []int
	// theVisibleBounds are the exact unrounded visible bounds of the paths, theRenderingBounds
	// are the 16px-rounded rendering bounds of the paths of a flush, theStencilOrigins are the
	// coordinate origins subtracted in stencil triangle emission (equal to theRenderingBounds[i].Min
	// except for origin-normalized strokes), and theContained whether each path lies in them.
	theVisibleBounds   []image.Rectangle
	theRenderingBounds []image.Rectangle
	theStencilOrigins  []image.Point
	theContained       []bool
	thePathCountUse    recent.Peak

	// Scratch paths reused during deferred stroke tessellation, protected by theFillPathM.
	theStrokeScratchPath     Path
	theStrokeNormScratchPath Path
	theStrokeSubPathsUse     recent.Peak
	theStrokeOpsUse          recent.Peak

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
			cap(theStencilOrigins) > 0 ||
			cap(theContained) > 0 ||
			cap(theStencilGroups) > 0 ||
			cap(thePathNext) > 0 ||
			cap(theStrokeScratchPath.subPaths) > 0 ||
			cap(theStrokeScratchPath.opsBuf) > 0 ||
			cap(theStrokeNormScratchPath.subPaths) > 0 ||
			cap(theStrokeNormScratchPath.opsBuf) > 0,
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

func observeStrokeScratch(p *Path) {
	subPaths := len(p.subPaths)
	var ops int
	for i := range p.subPaths {
		ops += len(p.subPaths[i].ops)
	}
	theStrokeSubPathsUse.ObserveNow(subPaths)
	theStrokeOpsUse.ObserveNow(ops)
}

func shrinkStrokeScratchPath(p *Path, spLimit, opsLimit int) {
	if cap(p.opsBuf) > opsLimit {
		p.opsBuf = nil
	}
	if cap(p.subPaths) > spLimit {
		p.subPaths = nil
		return
	}
	if cap(p.subPaths) > 0 {
		all := p.subPaths[:cap(p.subPaths)]
		var totalOpsCap int
		for i := range all {
			totalOpsCap += cap(all[i].ops)
		}
		if totalOpsCap > opsLimit {
			p.subPaths = nil
		}
	}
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
		theStencilOrigins = nil
		theContained = nil
		theStencilGroups = nil
		thePathNext = nil
	} else {
		limit := recent.ShrinkFactor * max(pathPeak, minRetainedPathScratch)
		if cap(theVisibleBounds) > limit {
			theVisibleBounds = nil
		}
		if cap(theRenderingBounds) > limit {
			theRenderingBounds = nil
		}
		if cap(theStencilOrigins) > limit {
			theStencilOrigins = nil
		}
		if cap(theContained) > limit {
			theContained = nil
		}
		if cap(theStencilGroups) > limit {
			theStencilGroups = nil
		}
		if cap(thePathNext) > limit {
			thePathNext = nil
		}
	}

	theStrokeSubPathsUse.AdvanceTo(now)
	theStrokeOpsUse.AdvanceTo(now)
	spPeak := theStrokeSubPathsUse.Max()
	opsPeak := theStrokeOpsUse.Max()
	if pathPeak == 0 || (spPeak == 0 && opsPeak == 0) {
		theStrokeScratchPath = Path{}
		theStrokeNormScratchPath = Path{}
	} else {
		spLimit := recent.ShrinkFactor * max(spPeak, minRetainedStrokeSubPaths)
		opsLimit := recent.ShrinkFactor * max(opsPeak, minRetainedStrokeOps)
		shrinkStrokeScratchPath(&theStrokeScratchPath, spLimit, opsLimit)
		shrinkStrokeScratchPath(&theStrokeNormScratchPath, spLimit, opsLimit)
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

// theStrokeTessellationCountForTesting counts AddStroke calls executed by fillPaths. Protected by theFillPathM.
var theStrokeTessellationCountForTesting int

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

// drawZeroCoverQuad blends a transparent zero source over tile using f.blend for empty tiles
// whose blend does not preserve the destination on zero source.
func (f *fillPathsState) drawZeroCoverQuad(dst *ggfx.Image, tile image.Rectangle) {
	vs := [4]ggfx.Vertex{
		{DstX: float32(tile.Min.X), DstY: float32(tile.Min.Y), SrcX: 1, SrcY: 1},
		{DstX: float32(tile.Max.X), DstY: float32(tile.Min.Y), SrcX: 1, SrcY: 1},
		{DstX: float32(tile.Min.X), DstY: float32(tile.Max.Y), SrcX: 1, SrcY: 1},
		{DstX: float32(tile.Max.X), DstY: float32(tile.Max.Y), SrcX: 1, SrcY: 1},
	}
	is := [6]uint32{0, 1, 2, 1, 2, 3}
	op := &ggfx.DrawTrianglesOptions{
		ColorScaleMode: ggfx.ColorScaleModePremultipliedAlpha,
		Blend:          f.blend,
	}
	theDrawCallCountForTesting++
	noteRenderTarget(dst)
	f.coverTarget.Store(dst)
	defer f.coverTarget.Store(nil)
	dst.DrawTriangles(vs[:], is[:], whiteSubImage(), op)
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

// appendStencilTrianglesAA appends the stencil triangles of path for all 8 AA samples in a single
// pass over each sub-path, placing samples 0..3 at origin0 and samples 4..7 at origin1.
//
// Each vertex coordinate preserves the exact float32 evaluation order ((p.x - px) + oac.offsetX) + ox
// so cached and freshly drawn stencil texels match bit-for-bit.
func appendStencilTrianglesAA(vs []ggfx.Vertex, is []uint32, path *Path, pp, origin0, origin1 image.Point, bezier bool) ([]ggfx.Vertex, []uint32) {
	px, py := float32(pp.X), float32(pp.Y)
	ox0, oy0 := float32(origin0.X), float32(origin0.Y)
	ox1, oy1 := float32(origin1.X), float32(origin1.Y)
	o0, o1, o2, o3 := offsetAndColorsAA[0], offsetAndColorsAA[1], offsetAndColorsAA[2], offsetAndColorsAA[3]
	o4, o5, o6, o7 := offsetAndColorsAA[4], offsetAndColorsAA[5], offsetAndColorsAA[6], offsetAndColorsAA[7]

	for i := range path.subPaths {
		subPath := &path.subPaths[i]
		if !subPath.isValid() {
			continue
		}

		cur := subPath.start
		if bezier {
			var nQuads int
			for _, op := range subPath.ops {
				if op.typ == opTypeQuadTo {
					nQuads++
				}
			}
			if nQuads == 0 {
				continue
			}
			vs = slices.Grow(vs, 24*nQuads)
			is = slices.Grow(is, 24*nQuads)
			for _, op := range subPath.ops {
				switch op.typ {
				case opTypeLineTo:
					cur = op.p1
				case opTypeQuadTo:
					dx0, dy0 := cur.x-px, cur.y-py
					dx1, dy1 := op.p1.x-px, op.p1.y-py
					dx2, dy2 := op.p2.x-px, op.p2.y-py
					for s := range 8 {
						oac := offsetAndColorsAA[s]
						ox, oy := ox0, oy0
						if s >= 4 {
							ox, oy = ox1, oy1
						}
						idx := uint32(len(vs))
						vs = append(vs,
							ggfx.Vertex{
								DstX:   (dx0 + oac.offsetX) + ox,
								DstY:   (dy0 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
							},
							ggfx.Vertex{
								DstX:   (dx1 + oac.offsetX) + ox,
								DstY:   (dy1 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
								Custom0: 0.5,
							},
							ggfx.Vertex{
								DstX:   (dx2 + oac.offsetX) + ox,
								DstY:   (dy2 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
								Custom0: 1, Custom1: 1,
							},
						)
						is = append(is, idx, idx+1, idx+2)
					}
					cur = op.p2
				}
			}
			continue
		}

		nOps := len(subPath.ops)
		if nOps < 2 {
			continue
		}
		vs = slices.Grow(vs, 8*(nOps+1))
		is = slices.Grow(is, 8*3*(nOps-1))
		originBase := uint32(len(vs))
		dx, dy := cur.x-px, cur.y-py
		vs = append(vs,
			ggfx.Vertex{DstX: (dx + o0.offsetX) + ox0, DstY: (dy + o0.offsetY) + oy0, ColorR: o0.colorR, ColorG: o0.colorG, ColorB: o0.colorB, ColorA: o0.colorA},
			ggfx.Vertex{DstX: (dx + o1.offsetX) + ox0, DstY: (dy + o1.offsetY) + oy0, ColorR: o1.colorR, ColorG: o1.colorG, ColorB: o1.colorB, ColorA: o1.colorA},
			ggfx.Vertex{DstX: (dx + o2.offsetX) + ox0, DstY: (dy + o2.offsetY) + oy0, ColorR: o2.colorR, ColorG: o2.colorG, ColorB: o2.colorB, ColorA: o2.colorA},
			ggfx.Vertex{DstX: (dx + o3.offsetX) + ox0, DstY: (dy + o3.offsetY) + oy0, ColorR: o3.colorR, ColorG: o3.colorG, ColorB: o3.colorB, ColorA: o3.colorA},
			ggfx.Vertex{DstX: (dx + o4.offsetX) + ox1, DstY: (dy + o4.offsetY) + oy1, ColorR: o4.colorR, ColorG: o4.colorG, ColorB: o4.colorB, ColorA: o4.colorA},
			ggfx.Vertex{DstX: (dx + o5.offsetX) + ox1, DstY: (dy + o5.offsetY) + oy1, ColorR: o5.colorR, ColorG: o5.colorG, ColorB: o5.colorB, ColorA: o5.colorA},
			ggfx.Vertex{DstX: (dx + o6.offsetX) + ox1, DstY: (dy + o6.offsetY) + oy1, ColorR: o6.colorR, ColorG: o6.colorG, ColorB: o6.colorB, ColorA: o6.colorA},
			ggfx.Vertex{DstX: (dx + o7.offsetX) + ox1, DstY: (dy + o7.offsetY) + oy1, ColorR: o7.colorR, ColorG: o7.colorG, ColorB: o7.colorB, ColorA: o7.colorA},
		)
		for k := range nOps {
			p := subPath.endAtOp(k)
			dx, dy := p.x-px, p.y-py
			vs = append(vs,
				ggfx.Vertex{DstX: (dx + o0.offsetX) + ox0, DstY: (dy + o0.offsetY) + oy0, ColorR: o0.colorR, ColorG: o0.colorG, ColorB: o0.colorB, ColorA: o0.colorA},
				ggfx.Vertex{DstX: (dx + o1.offsetX) + ox0, DstY: (dy + o1.offsetY) + oy0, ColorR: o1.colorR, ColorG: o1.colorG, ColorB: o1.colorB, ColorA: o1.colorA},
				ggfx.Vertex{DstX: (dx + o2.offsetX) + ox0, DstY: (dy + o2.offsetY) + oy0, ColorR: o2.colorR, ColorG: o2.colorG, ColorB: o2.colorB, ColorA: o2.colorA},
				ggfx.Vertex{DstX: (dx + o3.offsetX) + ox0, DstY: (dy + o3.offsetY) + oy0, ColorR: o3.colorR, ColorG: o3.colorG, ColorB: o3.colorB, ColorA: o3.colorA},
				ggfx.Vertex{DstX: (dx + o4.offsetX) + ox1, DstY: (dy + o4.offsetY) + oy1, ColorR: o4.colorR, ColorG: o4.colorG, ColorB: o4.colorB, ColorA: o4.colorA},
				ggfx.Vertex{DstX: (dx + o5.offsetX) + ox1, DstY: (dy + o5.offsetY) + oy1, ColorR: o5.colorR, ColorG: o5.colorG, ColorB: o5.colorB, ColorA: o5.colorA},
				ggfx.Vertex{DstX: (dx + o6.offsetX) + ox1, DstY: (dy + o6.offsetY) + oy1, ColorR: o6.colorR, ColorG: o6.colorG, ColorB: o6.colorB, ColorA: o6.colorA},
				ggfx.Vertex{DstX: (dx + o7.offsetX) + ox1, DstY: (dy + o7.offsetY) + oy1, ColorR: o7.colorR, ColorG: o7.colorG, ColorB: o7.colorB, ColorA: o7.colorA},
			)
			if k > 0 {
				prevBase := originBase + uint32(k)*8
				nextBase := prevBase + 8
				is = append(is,
					prevBase+0, originBase+0, nextBase+0,
					prevBase+1, originBase+1, nextBase+1,
					prevBase+2, originBase+2, nextBase+2,
					prevBase+3, originBase+3, nextBase+3,
					prevBase+4, originBase+4, nextBase+4,
					prevBase+5, originBase+5, nextBase+5,
					prevBase+6, originBase+6, nextBase+6,
					prevBase+7, originBase+7, nextBase+7,
				)
			}
		}
	}
	return vs, is
}

// appendStencilTrianglesBatch appends the stencil triangles of path for all samples in oacs
// targeting a single stencil buffer at origin in one pass over each sub-path.
func appendStencilTrianglesBatch(vs []ggfx.Vertex, is []uint32, path *Path, oacs []offsetAndColor, pp, origin image.Point, bezier bool) ([]ggfx.Vertex, []uint32) {
	px, py := float32(pp.X), float32(pp.Y)
	ox, oy := float32(origin.X), float32(origin.Y)
	m := len(oacs)

	for i := range path.subPaths {
		subPath := &path.subPaths[i]
		if !subPath.isValid() {
			continue
		}

		cur := subPath.start
		if bezier {
			var nQuads int
			for _, op := range subPath.ops {
				if op.typ == opTypeQuadTo {
					nQuads++
				}
			}
			if nQuads == 0 {
				continue
			}
			vs = slices.Grow(vs, 3*m*nQuads)
			is = slices.Grow(is, 3*m*nQuads)
			for _, op := range subPath.ops {
				switch op.typ {
				case opTypeLineTo:
					cur = op.p1
				case opTypeQuadTo:
					dx0, dy0 := cur.x-px, cur.y-py
					dx1, dy1 := op.p1.x-px, op.p1.y-py
					dx2, dy2 := op.p2.x-px, op.p2.y-py
					for _, oac := range oacs {
						idx := uint32(len(vs))
						vs = append(vs,
							ggfx.Vertex{
								DstX:   (dx0 + oac.offsetX) + ox,
								DstY:   (dy0 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
							},
							ggfx.Vertex{
								DstX:   (dx1 + oac.offsetX) + ox,
								DstY:   (dy1 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
								Custom0: 0.5,
							},
							ggfx.Vertex{
								DstX:   (dx2 + oac.offsetX) + ox,
								DstY:   (dy2 + oac.offsetY) + oy,
								ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
								Custom0: 1, Custom1: 1,
							},
						)
						is = append(is, idx, idx+1, idx+2)
					}
					cur = op.p2
				}
			}
			continue
		}

		nOps := len(subPath.ops)
		if nOps < 2 {
			continue
		}
		vs = slices.Grow(vs, m*(nOps+1))
		is = slices.Grow(is, m*3*(nOps-1))
		originBase := uint32(len(vs))
		dx, dy := cur.x-px, cur.y-py
		for _, oac := range oacs {
			vs = append(vs, ggfx.Vertex{
				DstX:   (dx + oac.offsetX) + ox,
				DstY:   (dy + oac.offsetY) + oy,
				ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
			})
		}
		um := uint32(m)
		for k := range nOps {
			p := subPath.endAtOp(k)
			dx, dy := p.x-px, p.y-py
			for _, oac := range oacs {
				vs = append(vs, ggfx.Vertex{
					DstX:   (dx + oac.offsetX) + ox,
					DstY:   (dy + oac.offsetY) + oy,
					ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
				})
			}
			if k > 0 {
				prevBase := originBase + uint32(k)*um
				nextBase := prevBase + um
				for s := range um {
					is = append(is, prevBase+s, originBase+s, nextBase+s)
				}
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
// all samples in oacs, translated from tile origin pp to stencil buffer origin, preserving original
// anchors and winding directions. Each triangle's AABB overlap against tile is tested once across
// all samples, and fan anchor and consecutive shared edge vertices are reused within each sub-path.
func appendStencilTrianglesForTile(vs []ggfx.Vertex, is []uint32, path *Path, oacs []offsetAndColor, pp, origin image.Point, tile image.Rectangle, bezier bool) ([]ggfx.Vertex, []uint32) {
	px, py := float32(pp.X), float32(pp.Y)
	ox, oy := float32(origin.X), float32(origin.Y)
	um := uint32(len(oacs))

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
						dx0, dy0 := cur.x-px, cur.y-py
						dx1, dy1 := op.p1.x-px, op.p1.y-py
						dx2, dy2 := op.p2.x-px, op.p2.y-py
						for _, oac := range oacs {
							idx := uint32(len(vs))
							vs = append(vs,
								ggfx.Vertex{
									DstX:   (dx0 + oac.offsetX) + ox,
									DstY:   (dy0 + oac.offsetY) + oy,
									ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
								},
								ggfx.Vertex{
									DstX:   (dx1 + oac.offsetX) + ox,
									DstY:   (dy1 + oac.offsetY) + oy,
									ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
									Custom0: 0.5,
								},
								ggfx.Vertex{
									DstX:   (dx2 + oac.offsetX) + ox,
									DstY:   (dy2 + oac.offsetY) + oy,
									ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
									Custom0: 1, Custom1: 1,
								},
							)
							is = append(is, idx, idx+1, idx+2)
						}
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
		var anchorBase, prevBase uint32
		hasAnchor := false
		lastK := -1
		for k := 1; k < len(subPath.ops); k++ {
			next := subPath.endAtOp(k)
			if triMayOverlapTile(prev, anchor, next, tile) {
				if !hasAnchor {
					anchorBase = uint32(len(vs))
					dx, dy := anchor.x-px, anchor.y-py
					for _, oac := range oacs {
						vs = append(vs, ggfx.Vertex{
							DstX:   (dx + oac.offsetX) + ox,
							DstY:   (dy + oac.offsetY) + oy,
							ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
						})
					}
					hasAnchor = true
				}
				if lastK != k-1 {
					prevBase = uint32(len(vs))
					dx, dy := prev.x-px, prev.y-py
					for _, oac := range oacs {
						vs = append(vs, ggfx.Vertex{
							DstX:   (dx + oac.offsetX) + ox,
							DstY:   (dy + oac.offsetY) + oy,
							ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
						})
					}
				}
				nextBase := uint32(len(vs))
				dx, dy := next.x-px, next.y-py
				for _, oac := range oacs {
					vs = append(vs, ggfx.Vertex{
						DstX:   (dx + oac.offsetX) + ox,
						DstY:   (dy + oac.offsetY) + oy,
						ColorR: oac.colorR, ColorG: oac.colorG, ColorB: oac.colorB, ColorA: oac.colorA,
					})
				}
				// Same winding order (prev, anchor, next) as appendStencilTrianglesBatch.
				for s := range um {
					is = append(is, prevBase+s, anchorBase+s, nextBase+s)
				}
				prevBase = nextBase
				lastK = k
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
