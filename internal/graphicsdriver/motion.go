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

package graphicsdriver

import (
	"image"
	"image/color"
	"math"
	"time"
)

// MotionProperty is what of a MotionLayer a MotionTrack moves.
type MotionProperty uint8

const (
	// MotionOpacity is the layer's opacity, 0 to 1, over what it holds.
	MotionOpacity MotionProperty = iota
	// MotionTranslateX and MotionTranslateY move the layer, in physical pixels along the axes
	// of what holds it: the surface, or its parent. Rotation and scale do not turn them.
	MotionTranslateX
	MotionTranslateY
	// MotionScale scales the layer about its anchor, both ways alike; MotionScaleX and
	// MotionScaleY one way each. A layer has either MotionScale or the two.
	MotionScale
	MotionScaleX
	MotionScaleY
	// MotionRotate turns the layer about its anchor, in radians, clockwise on the screen.
	MotionRotate
	// MotionFrame is which of the Frames of a layer of MotionFrames shows: the whole part of
	// the value, counted from 0, and no less than the first frame nor more than the last. A
	// track from 0 to the number of frames shows each for as long as the others. Its values
	// are gone between at a constant rate or by MotionStep: it has no MotionBezier. Only a
	// layer of MotionFrames has one.
	MotionFrame

	motionPropertyCount
)

// MotionPropertyCount is the number of MotionProperty values.
const MotionPropertyCount = int(motionPropertyCount)

// Rest returns the value p has with no track: opaque, unmoved, unscaled, unturned, at the first
// frame.
func (p MotionProperty) Rest() float32 {
	switch p {
	case MotionOpacity, MotionScale, MotionScaleX, MotionScaleY:
		return 1
	}
	return 0
}

// MotionEaseKind is how a MotionTrack gets from one value to the next.
type MotionEaseKind uint8

const (
	// MotionLinear goes at a constant rate.
	MotionLinear MotionEaseKind = iota
	// MotionStep keeps the earlier value until the later one's time, then jumps to it.
	MotionStep
	// MotionBezier goes as CSS's cubic-bezier(X1, Y1, X2, Y2) does.
	MotionBezier
)

// MotionEase is the easing of one segment of a MotionTrack. The zero value is linear.
type MotionEase struct {
	Kind           MotionEaseKind
	X1, Y1, X2, Y2 float32
}

// MotionTrack moves one property of a MotionLayer through Values over Duration, as the system's
// compositor computes it: the app draws nothing while it runs.
type MotionTrack struct {
	Property MotionProperty
	// Values are the property's values at Times. One value holds the property there, with no
	// motion; Duration and the fields after it are then ignored.
	Values []float32
	// Times are when in a pass, 0 at its start to 1 at its end, each of Values is reached: as
	// many as Values, the first 0, the last 1, none before the one it follows. Nil spaces them
	// evenly.
	Times []float32
	// Eases are the easings between each value and the next, one fewer than Values. Nil is
	// linear throughout.
	Eases []MotionEase
	// Duration is how long one pass through Values takes.
	Duration time.Duration
	// Repeat is how many passes run. 0 means 1; +Inf means without end.
	Repeat float64
	// Alternate runs every other pass backwards.
	Alternate bool
	// Hold keeps the first value before Begin and the last after the last pass. Otherwise the
	// property is at rest then (see MotionProperty.Rest).
	Hold bool
	// Begin is when the first pass starts, on the clock of time.Now; it may be past or to
	// come. The zero value is the moment of the SetMotionLayers call.
	//
	// A track given again with the same Begin, to 4 ms, and the same other fields goes on as
	// it was, and a track that is still at rest, running or ended is so however long its
	// window was hidden.
	Begin time.Time

	// keepPhase is set for a loop's track (see MotionLayerFromLoop).
	keepPhase bool
}

// KeepsPhase reports whether the track, given again with the same fields but Begin, goes on as it
// was whatever Begin says: a NativeLoop's Phase is where it starts, not where it is kept.
func (t *MotionTrack) KeepsPhase() bool {
	return t.keepPhase
}

// MotionContentKind is what a MotionLayer shows.
type MotionContentKind uint8

const (
	// MotionNone shows nothing: a layer that only holds others (see MotionLayer.Parent).
	MotionNone MotionContentKind = iota
	// MotionRect is a rectangle of Color with corners of CornerRadius.
	MotionRect
	// MotionSprite is Sprite's pixels, tinted with Color.
	MotionSprite
	// MotionImage is an image the GPU drew. No driver shows one yet.
	MotionImage
	// MotionFrames is Frames' pixels, one frame at a time, tinted with Color: a flip book, for
	// what no track moves, such as dashes that run along a path. The first frame shows unless
	// a track of MotionFrame says another.
	MotionFrames
)

// MotionContent is what a MotionLayer shows, filling its Frame.
type MotionContent struct {
	Kind MotionContentKind
	// Color fills a MotionRect and tints a MotionSprite or MotionFrames: each pixel is
	// multiplied by it. The zero value leaves the pixels as they are.
	Color color.NRGBA
	// CornerRadius rounds a MotionRect's corners, in physical pixels.
	CornerRadius float32
	// SpriteID and SpriteVersion name Sprite's pixels, or Frames': a driver keeps the image it
	// made of them, and does not look at pixels it was given under the same name before. With
	// SpriteID 0 they are named by the pixels, which are then hashed at every call.
	//
	// When MotionCaps.ResidentSprites is true and both SpriteID and SpriteVersion are non-zero,
	// a caller may omit CPU pixels (Sprite == nil for MotionSprite, or len(Frames) == 0 for
	// MotionFrames) to reference pixels already resident on the surface (see HasMotionSprite).
	// SetMotionLayers returns false without changing existing layers if the surface does not
	// hold matching resident GPU data.
	SpriteID      uint64
	SpriteVersion uint64
	// Sprite is premultiplied RGBA. It is copied when it has to be: the caller may change it
	// as soon as SetMotionLayers returns, under a new SpriteVersion.
	Sprite *image.RGBA
	// Frames are the pictures of MotionFrames: premultiplied RGBA images of one size, each of
	// which fills Frame as a Sprite does. They are copied as Sprite is. A driver keeps them
	// once, in the one image its layers show, side by side with a pixel around each, in its
	// pending layers and bounded per-surface LRU cache. More than MaxMotionFrames, or frames
	// whose image would be more than MaxMotionFramesSide pixels wide or high (see
	// MotionFramesGrid), are refused.
	Frames []*image.RGBA
}

// MotionInsets gives distances inward from the edges of a rectangle in physical pixels.
type MotionInsets struct {
	Top, Bottom, Left, Right float32
}

// MotionLayer is something the system's compositor shows over a surface and moves by itself: a
// spinner, a caret that blinks, a part of an animated picture. While only motion layers move,
// the app submits no GPU work.
type MotionLayer struct {
	// ID names the layer across calls, so that it keeps its place and its running tracks. 0
	// names it by its place in the list. IDs are unique in a list.
	ID uint64
	// Parent is the ID of the layer this one is in, which precedes it in the list, or 0 for a
	// layer on the surface. A layer moves, scales, turns and fades with its parent.
	Parent uint64
	// Frame is where the layer is with every track at rest, in physical pixels from the top
	// left of the surface or, in a parent, from the top left of the parent's Frame. It may be
	// empty, for a layer that only holds others.
	Frame image.Rectangle
	// Clip is what of the layer and of the layers in it shows, in Frame's coordinates. It
	// does not move with the layer. Empty with no ClipRadius or ClipFade is no clip but the surface's.
	Clip image.Rectangle
	// ClipRadius rounds Clip's corners, in physical pixels; Clip empty, it rounds Frame's.
	ClipRadius float32
	// ClipFade fades the layer and its children from clear at each edge of Clip to
	// full opacity at the given distance inward, using smoothstep. An empty Clip
	// uses Frame. Zero leaves an edge hard. Distances must be finite and nonnegative.
	// Each fade is limited to the clip extent. Overlapping fades multiply.
	ClipFade MotionInsets
	// Scale is physical pixels per point; 0 or less takes the first layer's, or 1.
	Scale float64
	// AnchorX and AnchorY are the point the layer scales and turns about, in physical pixels
	// from Frame's top left. It may lie outside Frame.
	AnchorX, AnchorY float32
	Content          MotionContent
	// Tracks move the layer; a property has at most one.
	Tracks []MotionTrack
}

// MotionCommit is when a surface shows the motion layers it was given.
type MotionCommit uint8

const (
	// MotionWithFrame shows them with the surface's next presented frame, in one step with it.
	MotionWithFrame MotionCommit = iota
	// MotionNow shows them before SetMotionLayers returns, with no frame and no GPU work.
	// A surface whose window is hidden shows them with its first frame back.
	MotionNow
)

// MotionCaps is what of motion layers a surface shows.
type MotionCaps struct {
	// Tracks: layers of MotionNone, MotionRect and MotionSprite with any tracks.
	Tracks bool
	// Images: MotionImage content.
	Images bool
	// CommitNow: MotionNow.
	CommitNow bool
	// Frames: MotionFrames content, and tracks of MotionFrame.
	Frames bool
	// ClipFade reports support for MotionLayer.ClipFade.
	ClipFade bool
	// ResidentSprites reports support for referencing GPU-resident keyed sprites and flip books
	// (SpriteID != 0 && SpriteVersion != 0) without CPU pixels (Sprite == nil or len(Frames) == 0),
	// and querying residency with HasMotionSprite.
	ResidentSprites bool
}

// MotionSurface is an optional capability for a surface that shows MotionLayers.
type MotionSurface interface {
	// MotionCaps reports what the surface shows now; nothing once it is disposed of.
	MotionCaps() MotionCaps
	// SetMotionLayers replaces the layers the surface shows, the later over the earlier, and
	// the loops set with LoopedSurface.SetLoops, which are layers too. It copies what it
	// keeps. It reports false, and changes nothing, when the surface cannot show layers such
	// as these. It may be called from any goroutine.
	SetMotionLayers(layers []MotionLayer, commit MotionCommit) bool
	// HasMotionSprite reports whether the surface currently holds a GPU-resident sprite or
	// flip book for (id, version) (both non-zero) in its pending layers or GPU caches.
	// It reports false when id == 0, version == 0, the surface does not support resident
	// sprites, or the surface is disposed. It may be called from any goroutine.
	HasMotionSprite(id, version uint64) bool
}

// MaxMotionKeys is the most values a MotionTrack has.
const MaxMotionKeys = 1024

// ValidMotionLayers reports whether layers are well formed (see MotionLayer and MotionTrack),
// MotionImage content and resident-sprite presence apart, which are for the driver to check.
func ValidMotionLayers(layers []MotionLayer) bool {
	var ids map[uint64]struct{}
	if len(layers) > 16 {
		ids = make(map[uint64]struct{}, len(layers))
	}
	for i := range layers {
		l := &layers[i]
		if l.Parent != 0 {
			if ids != nil {
				if _, ok := ids[l.Parent]; !ok {
					return false
				}
			} else {
				found := false
				for k := range i {
					if layers[k].ID == l.Parent {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
		}
		if l.ID != 0 {
			if ids != nil {
				if _, dup := ids[l.ID]; dup {
					return false
				}
				ids[l.ID] = struct{}{}
			} else {
				for k := range i {
					if layers[k].ID == l.ID {
						return false
					}
				}
			}
		}
		fade := l.ClipFade
		if !finite32(fade.Top, fade.Bottom, fade.Left, fade.Right) || min(fade.Top, fade.Bottom, fade.Left, fade.Right) < 0 {
			return false
		}
		if !finite32(l.AnchorX, l.AnchorY, l.ClipRadius, l.Content.CornerRadius) || math.IsNaN(l.Scale) || math.IsInf(l.Scale, 0) {
			return false
		}
		switch l.Content.Kind {
		case MotionNone, MotionRect, MotionImage:
		case MotionSprite:
			if l.Content.Sprite == nil && (l.Content.SpriteID == 0 || l.Content.SpriteVersion == 0) {
				return false
			}
		case MotionFrames:
			if len(l.Content.Frames) == 0 {
				if l.Content.SpriteID == 0 || l.Content.SpriteVersion == 0 {
					return false
				}
			} else if !ValidMotionFrames(l.Content.Frames) {
				return false
			}
		default:
			return false
		}
		var seen [motionPropertyCount]bool
		for j := range l.Tracks {
			t := &l.Tracks[j]
			if t.Property >= motionPropertyCount || seen[t.Property] {
				return false
			}
			seen[t.Property] = true
			if !ValidMotionTrack(t) {
				return false
			}
			if t.Property == MotionFrame {
				if l.Content.Kind != MotionFrames {
					return false
				}
				for _, e := range t.Eases {
					if e.Kind == MotionBezier {
						return false
					}
				}
				if len(l.Content.Frames) > 0 {
					if _, _, ok := MotionFrameKeys(t, len(l.Content.Frames)); !ok {
						return false
					}
				}
			}
		}
		if seen[MotionScale] && (seen[MotionScaleX] || seen[MotionScaleY]) {
			return false
		}
	}
	return true
}

// ValidMotionTrack reports whether t is a well-formed MotionTrack.
func ValidMotionTrack(t *MotionTrack) bool {
	n := len(t.Values)
	if n == 0 || n > MaxMotionKeys || !finite32(t.Values...) {
		return false
	}
	if n == 1 {
		return true
	}
	if t.Duration <= 0 || math.IsNaN(t.Repeat) || t.Repeat < 0 {
		return false
	}
	if t.Times != nil {
		if len(t.Times) != n || t.Times[0] != 0 || t.Times[n-1] != 1 {
			return false
		}
		for k := 1; k < n; k++ {
			if !(t.Times[k] >= t.Times[k-1]) {
				return false
			}
		}
	}
	if t.Eases != nil {
		if len(t.Eases) != n-1 {
			return false
		}
		for _, e := range t.Eases {
			switch e.Kind {
			case MotionLinear, MotionStep:
			case MotionBezier:
				// As in CSS, the curve's times stay within the segment.
				if !finite32(e.X1, e.Y1, e.X2, e.Y2) || e.X1 < 0 || e.X1 > 1 || e.X2 < 0 || e.X2 > 1 {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// ValidMotionFrames reports whether frames are the pictures of a flip book: some, of one size,
// that fit in one image.
func ValidMotionFrames(frames []*image.RGBA) bool {
	if len(frames) == 0 || len(frames) > MaxMotionFrames || frames[0] == nil {
		return false
	}
	size := frames[0].Bounds().Size()
	for _, f := range frames[1:] {
		if f == nil || f.Bounds().Size() != size {
			return false
		}
	}
	if size.X <= 0 || size.Y <= 0 {
		// As a sprite of no pixels, they show nothing.
		return true
	}
	_, ok := MotionFramesGrid(size.X, size.Y, len(frames))
	return ok
}

// MaxMotionFrames is the most frames a flip book has.
const MaxMotionFrames = 4096

// MaxMotionFramesSide is the most pixels, wide or high, of the one image that holds the frames
// of a flip book.
const MaxMotionFramesSide = 8192

// MotionFrameGrid is how the frames of a flip book lie in one image: Count frames of W by H
// pixels in rows of Cols, each with one pixel around it that repeats its edge, so that a frame
// shown larger or smaller than it is takes nothing from the frames beside it.
type MotionFrameGrid struct {
	Count, Cols, Rows int
	W, H              int
}

// Size returns the size of the image, in pixels.
func (g MotionFrameGrid) Size() (w, h int) {
	return g.Cols * (g.W + 2), g.Rows * (g.H + 2)
}

// Origin returns where in the image the top left pixel of frame i is. A frame before the first
// is the first, and one after the last the last.
func (g MotionFrameGrid) Origin(i int) (x, y int) {
	i = min(max(i, 0), g.Count-1)
	return (i%g.Cols)*(g.W+2) + 1, (i/g.Cols)*(g.H+2) + 1
}

// MotionFramesGrid returns the grid of n frames of w by h pixels: the one of the fewest columns
// that is no higher than it is wide, or of fewer rows when that is too high. It reports false
// when there is no frame or more than MaxMotionFrames, a frame has no pixels, or no grid is
// within MaxMotionFramesSide.
func MotionFramesGrid(w, h, n int) (MotionFrameGrid, bool) {
	if w <= 0 || h <= 0 || n <= 0 || n > MaxMotionFrames || w+2 > MaxMotionFramesSide || h+2 > MaxMotionFramesSide {
		return MotionFrameGrid{}, false
	}
	cellW, cellH := w+2, h+2
	maxCols := min(MaxMotionFramesSide/cellW, n)
	cols := 1
	for cols < maxCols && cols*cellW < (n+cols-1)/cols*cellH {
		cols++
	}
	rows := (n + cols - 1) / cols
	if rows*cellH > MaxMotionFramesSide {
		cols = maxCols
		rows = (n + cols - 1) / cols
		if rows*cellH > MaxMotionFramesSide {
			return MotionFrameGrid{}, false
		}
	}
	return MotionFrameGrid{Count: n, Cols: cols, Rows: rows, W: w, H: h}, true
}

// PackMotionFrames returns the one image of frames as g lays them out, which is the grid of
// their size and number. Every frame has the pixels its bounds say.
func PackMotionFrames(frames []*image.RGBA, g MotionFrameGrid) *image.RGBA {
	aw, ah := g.Size()
	atlas := image.NewRGBA(image.Rect(0, 0, aw, ah))
	for i, f := range frames {
		x0, y0 := g.Origin(i)
		for y := range g.H {
			src := f.Pix[y*f.Stride : y*f.Stride+4*g.W]
			row := atlas.Pix[(y0+y)*atlas.Stride+4*(x0-1):]
			copy(row[4:], src)
			copy(row[:4], src[:4])
			copy(row[4*(g.W+1):4*(g.W+2)], src[4*(g.W-1):])
		}
		// The rows above and below repeat the first and the last, corners included.
		rowLen := 4 * (g.W + 2)
		first := (y0)*atlas.Stride + 4*(x0-1)
		last := (y0+g.H-1)*atlas.Stride + 4*(x0-1)
		copy(atlas.Pix[first-atlas.Stride:first-atlas.Stride+rowLen], atlas.Pix[first:first+rowLen])
		copy(atlas.Pix[last+atlas.Stride:last+atlas.Stride+rowLen], atlas.Pix[last:last+rowLen])
	}
	return atlas
}

// motionFrameEnd is how long before the end of a pass, as a part of it, a frame first reached at
// the very end shows from: a track that holds stays at what shows just short of its end.
const motionFrameEnd = 1e-6

// MotionFrameKeys returns what a track of MotionFrame shows of n frames in the course of a pass:
// frame values[i] from times[i] until times[i+1]. The last time is 1 and the last value the one
// before it over again, so that they are a track's values and times. A track that shows one
// frame throughout has that one value and no times. It reports false for more than
// MaxMotionKeys values.
func MotionFrameKeys(t *MotionTrack, n int) (values, times []float32, ok bool) {
	_, _, _, values, times, ok = AppendMotionFrameKeys(nil, nil, nil, t, n)
	return values, times, ok
}

// AppendMotionFrameKeys is MotionFrameKeys appending onto caller-owned buffers dstValues and
// dstTimes and reusing scratchAts for intermediate timestamps, so steady-state callers make zero
// heap allocations. On failure dstValues and dstTimes are rolled back to their input lengths.
func AppendMotionFrameKeys(dstValues, dstTimes []float32, scratchAts []float64, t *MotionTrack, n int) (
	bufValues, bufTimes []float32,
	bufAts []float64,
	values, times []float32,
	ok bool,
) {
	count := len(t.Values)
	if count == 0 || n <= 0 {
		return dstValues, dstTimes, scratchAts[:0], nil, nil, false
	}
	vStart := len(dstValues)
	tStart := len(dstTimes)
	ats := scratchAts[:0]
	last := float64(n - 1)

	appendShow := func(when float64, f float32) {
		for len(ats) > 0 && ats[len(ats)-1] >= when {
			dstValues = dstValues[:len(dstValues)-1]
			ats = ats[:len(ats)-1]
		}
		if len(dstValues) > vStart && dstValues[len(dstValues)-1] == f {
			return
		}
		dstValues = append(dstValues, f)
		ats = append(ats, when)
	}

	v0 := float32(min(max(math.Floor(float64(t.Values[0])), 0), last))
	appendShow(0, v0)
	for k := 0; k+1 < count; k++ {
		a, b := float64(t.Values[k]), float64(t.Values[k+1])
		var t0, t1 float64
		if t.Times != nil {
			t0, t1 = float64(t.Times[k]), float64(t.Times[k+1])
		} else {
			inv := 1.0 / float64(count-1)
			t0, t1 = float64(k)*inv, float64(k+1)*inv
		}
		switch {
		case a == b:
		case t1 <= t0 || (t.Eases != nil && t.Eases[k].Kind == MotionStep):
			appendShow(t1, float32(min(max(math.Floor(b), 0), last)))
		case b > a:
			// The whole part changes where the value passes a whole number. Those below the
			// first frame and above the last change nothing.
			for m := max(math.Floor(a)+1, 1); m <= b && m <= last; m++ {
				appendShow(t0+(m-a)/(b-a)*(t1-t0), float32(min(max(math.Floor(m), 0), last)))
			}
		default:
			// Going down, frame m-1 shows from where the value is below m.
			for m := min(math.Floor(a), last); m > b && m >= 1; m-- {
				appendShow(t0+(a-m)/(a-b)*(t1-t0), float32(min(max(math.Floor(m-1), 0), last)))
			}
		}
		if len(dstValues)-vStart > MaxMotionKeys {
			return dstValues[:vStart], dstTimes[:tStart], ats[:0], nil, nil, false
		}
	}
	if len(dstValues)-vStart == 1 {
		return dstValues, dstTimes, ats[:0], dstValues[vStart:], nil, true
	}
	if i := len(ats) - 1; ats[i] >= 1 {
		ats[i] = max(ats[i-1], 1-motionFrameEnd)
	}
	dstValues = append(dstValues, dstValues[len(dstValues)-1])
	ats = append(ats, 1)
	if len(dstValues)-vStart > MaxMotionKeys {
		return dstValues[:vStart], dstTimes[:tStart], ats[:0], nil, nil, false
	}
	for _, v := range ats {
		dstTimes = append(dstTimes, float32(v))
	}
	return dstValues, dstTimes, ats[:0], dstValues[vStart:], dstTimes[tStart:], true
}

func finite32(vs ...float32) bool {
	for _, v := range vs {
		if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
	}
	return true
}

// easeInEaseOut is Core Animation's easing of that name, which loops pulse and hop with.
var easeInEaseOut = MotionEase{Kind: MotionBezier, X1: 0.42, Y1: 0, X2: 0.58, Y2: 1}

// MotionLayerFromLoop returns the motion layer that shows and moves as lp does, for a loop that
// is Phase into its period at now. It reports false for a loop that shows nothing or carries
// non-finite parameters: one with no bounds, no period, non-finite floats, or an unknown kind.
// Every layer returned with ok == true satisfies ValidMotionLayers.
func MotionLayerFromLoop(lp *NativeLoop, now time.Time) (MotionLayer, bool) {
	if lp == nil || lp.Bounds.Empty() || lp.Period <= 0 {
		return MotionLayer{}, false
	}
	if !finite32(lp.ClipRadius, lp.CornerRadius) || math.IsNaN(lp.Scale) || math.IsInf(lp.Scale, 0) {
		return MotionLayer{}, false
	}
	l := MotionLayer{
		ID:         lp.ID,
		Frame:      lp.Bounds,
		Clip:       lp.Clip,
		ClipRadius: lp.ClipRadius,
		Scale:      lp.Scale,
		AnchorX:    float32(lp.Bounds.Dx()) / 2,
		AnchorY:    float32(lp.Bounds.Dy()) / 2,
	}
	switch {
	case lp.Sprite == nil:
		l.Content = MotionContent{Kind: MotionRect, Color: lp.Color, CornerRadius: lp.CornerRadius}
	case lp.Color.A == 0:
		// A loop's sprite is always tinted, to nothing by a clear color.
	default:
		l.Content = MotionContent{Kind: MotionSprite, Color: lp.Color, SpriteID: lp.SpriteID, Sprite: lp.Sprite}
	}
	t := MotionTrack{Duration: lp.Period, Repeat: math.Inf(1), Begin: now.Add(-max(lp.Phase, 0)), keepPhase: true}
	switch lp.Kind {
	case NativeLoopRotate:
		t.Property = MotionRotate
		t.Values = []float32{0, 2 * math.Pi}
	case NativeLoopPulse:
		if !finite32(lp.MinOpacity) {
			return MotionLayer{}, false
		}
		t.Property = MotionOpacity
		t.Values = []float32{1, min(max(lp.MinOpacity, 0), 1), 1}
		t.Times = []float32{0, 0.5, 1}
		t.Eases = []MotionEase{easeInEaseOut, easeInEaseOut}
	case NativeLoopHop:
		if !finite32(lp.HopPx) {
			return MotionLayer{}, false
		}
		t.Property = MotionTranslateY
		t.Values = []float32{0, lp.HopPx, 0}
		t.Times = []float32{0, 0.5, 1}
		t.Eases = []MotionEase{easeInEaseOut, easeInEaseOut}
	default:
		return MotionLayer{}, false
	}
	l.Tracks = []MotionTrack{t}
	return l, true
}
