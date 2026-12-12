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

	motionPropertyCount
)

// MotionPropertyCount is the number of MotionProperty values.
const MotionPropertyCount = int(motionPropertyCount)

// Rest returns the value p has with no track: opaque, unmoved, unscaled, unturned.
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
)

// MotionContent is what a MotionLayer shows, filling its Frame.
type MotionContent struct {
	Kind MotionContentKind
	// Color fills a MotionRect and tints a MotionSprite: each pixel of the sprite is multiplied
	// by it. The zero value leaves a sprite as it is.
	Color color.NRGBA
	// CornerRadius rounds a MotionRect's corners, in physical pixels.
	CornerRadius float32
	// SpriteID and SpriteVersion name Sprite's pixels: a driver keeps the image it made of
	// them, and does not look at pixels it was given under the same name before. A sprite with
	// SpriteID 0 is named by its pixels, which are then hashed at every call.
	SpriteID      uint64
	SpriteVersion uint64
	// Sprite is premultiplied RGBA. It is copied when it has to be: the caller may change it
	// as soon as SetMotionLayers returns, under a new SpriteVersion.
	Sprite *image.RGBA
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
	// does not move with the layer. Empty with no ClipRadius is no clip but the surface's.
	Clip image.Rectangle
	// ClipRadius rounds Clip's corners, in physical pixels; Clip empty, it rounds Frame's.
	ClipRadius float32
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
}

// MaxMotionKeys is the most values a MotionTrack has.
const MaxMotionKeys = 1024

// ValidMotionLayers reports whether layers are well formed (see MotionLayer and MotionTrack),
// MotionImage content apart, which is for the driver to refuse.
func ValidMotionLayers(layers []MotionLayer) bool {
	ids := make(map[uint64]struct{}, len(layers))
	for i := range layers {
		l := &layers[i]
		if l.Parent != 0 {
			if _, ok := ids[l.Parent]; !ok {
				return false
			}
		}
		if l.ID != 0 {
			if _, dup := ids[l.ID]; dup {
				return false
			}
			ids[l.ID] = struct{}{}
		}
		if !finite32(l.AnchorX, l.AnchorY, l.ClipRadius, l.Content.CornerRadius) || math.IsNaN(l.Scale) || math.IsInf(l.Scale, 0) {
			return false
		}
		switch l.Content.Kind {
		case MotionNone, MotionRect, MotionImage:
		case MotionSprite:
			if l.Content.Sprite == nil {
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
			if !validMotionTrack(t) {
				return false
			}
		}
		if seen[MotionScale] && (seen[MotionScaleX] || seen[MotionScaleY]) {
			return false
		}
	}
	return true
}

func validMotionTrack(t *MotionTrack) bool {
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
// is Phase into its period at now. It reports false for a loop that shows nothing: one with no
// bounds, no period or a kind it does not know.
func MotionLayerFromLoop(lp *NativeLoop, now time.Time) (MotionLayer, bool) {
	if lp.Bounds.Empty() || lp.Period <= 0 {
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
		t.Property = MotionOpacity
		t.Values = []float32{1, min(max(lp.MinOpacity, 0), 1), 1}
		t.Times = []float32{0, 0.5, 1}
		t.Eases = []MotionEase{easeInEaseOut, easeInEaseOut}
	case NativeLoopHop:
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
