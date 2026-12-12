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

package graphicsdriver_test

import (
	"image"
	"image/color"
	"math"
	"testing"
	"time"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func TestValidMotionLayers(t *testing.T) {
	type (
		layer = graphicsdriver.MotionLayer
		track = graphicsdriver.MotionTrack
		ease  = graphicsdriver.MotionEase
	)
	nan := float32(math.NaN())
	inf := float32(math.Inf(1))
	sprite := image.NewRGBA(image.Rect(0, 0, 2, 2))
	moving := func(change func(*track)) []layer {
		tr := track{Property: graphicsdriver.MotionOpacity, Values: []float32{1, 0, 1}, Duration: time.Second}
		change(&tr)
		return []layer{{ID: 1, Tracks: []track{tr}}}
	}
	many := make([]float32, graphicsdriver.MaxMotionKeys+1)
	tests := []struct {
		name   string
		layers []layer
		want   bool
	}{
		{"none", nil, true},
		{"a layer with nothing", []layer{{}}, true},
		{"layers with no ID", []layer{{}, {}, {}}, true},
		{"an ID twice", []layer{{ID: 4}, {ID: 4}}, false},
		{"a parent before", []layer{{ID: 4}, {ID: 5, Parent: 4}, {Parent: 5}}, true},
		{"a parent after", []layer{{ID: 5, Parent: 4}, {ID: 4}}, false},
		{"a parent not there", []layer{{ID: 5, Parent: 4}}, false},
		{"its own parent", []layer{{ID: 5, Parent: 5}}, false},
		{"an anchor outside the frame", []layer{{Frame: image.Rect(0, 0, 4, 4), AnchorX: -30, AnchorY: 900}}, true},
		{"an anchor that is no number", []layer{{AnchorX: nan}}, false},
		{"a scale that is no number", []layer{{Scale: math.NaN()}}, false},
		{"a clip radius without end", []layer{{ClipRadius: inf}}, false},
		{"a rect", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{A: 0xff}}}}, true},
		{"a sprite", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: sprite}}}, true},
		{"a sprite with no pixels", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite}}}, false},
		{"an image, for the driver to refuse", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionImage}}}, true},
		{"a kind unknown", []layer{{Content: graphicsdriver.MotionContent{Kind: 9}}}, false},

		{"a track", moving(func(*track) {}), true},
		{"one value, and nothing else", []layer{{Tracks: []track{{Property: graphicsdriver.MotionRotate, Values: []float32{1}}}}}, true},
		{"no values", moving(func(t *track) { t.Values = nil }), false},
		{"too many values", moving(func(t *track) { t.Values = many }), false},
		{"a value that is no number", moving(func(t *track) { t.Values[1] = nan }), false},
		{"a property unknown", moving(func(t *track) { t.Property = graphicsdriver.MotionProperty(graphicsdriver.MotionPropertyCount) }), false},
		{"no duration", moving(func(t *track) { t.Duration = 0 }), false},
		{"a duration before zero", moving(func(t *track) { t.Duration = -time.Second }), false},
		{"without end", moving(func(t *track) { t.Repeat = math.Inf(1) }), true},
		{"part of a pass", moving(func(t *track) { t.Repeat = 0.25 }), true},
		{"passes before zero", moving(func(t *track) { t.Repeat = -1 }), false},
		{"passes that are no number", moving(func(t *track) { t.Repeat = math.NaN() }), false},
		{"times", moving(func(t *track) { t.Times = []float32{0, 0.3, 1} }), true},
		{"two values at one time", moving(func(t *track) { t.Times = []float32{0, 0, 1} }), true},
		{"times too few", moving(func(t *track) { t.Times = []float32{0, 1} }), false},
		{"times that go back", moving(func(t *track) { t.Times = []float32{0, 0.6, 0.5} }), false},
		{"times not from 0", moving(func(t *track) { t.Times = []float32{0.1, 0.5, 1} }), false},
		{"times not to 1", moving(func(t *track) { t.Times = []float32{0, 0.5, 0.9} }), false},
		{"a time that is no number", moving(func(t *track) { t.Times = []float32{0, nan, 1} }), false},
		{"eases", moving(func(t *track) {
			t.Eases = []ease{{Kind: graphicsdriver.MotionStep}, {Kind: graphicsdriver.MotionBezier, X1: 0.4, Y1: -2, X2: 0.6, Y2: 3}}
		}), true},
		{"eases too many", moving(func(t *track) { t.Eases = make([]ease, 3) }), false},
		{"an ease unknown", moving(func(t *track) { t.Eases = []ease{{Kind: 7}, {}} }), false},
		{"a bezier that goes back in time", moving(func(t *track) {
			t.Eases = []ease{{Kind: graphicsdriver.MotionBezier, X1: 1.2, X2: 0.5, Y2: 1}, {}}
		}), false},
		{"a bezier that is no number", moving(func(t *track) {
			t.Eases = []ease{{Kind: graphicsdriver.MotionBezier, Y1: nan}, {}}
		}), false},

		{"a property twice", []layer{{Tracks: []track{
			{Property: graphicsdriver.MotionRotate, Values: []float32{1}}, {Property: graphicsdriver.MotionRotate, Values: []float32{2}},
		}}}, false},
		{"the same property in two layers", []layer{
			{Tracks: []track{{Property: graphicsdriver.MotionRotate, Values: []float32{1}}}},
			{Tracks: []track{{Property: graphicsdriver.MotionRotate, Values: []float32{2}}}},
		}, true},
		{"a scale each way", []layer{{Tracks: []track{
			{Property: graphicsdriver.MotionScaleX, Values: []float32{1}}, {Property: graphicsdriver.MotionScaleY, Values: []float32{2}},
		}}}, true},
		{"a scale both ways and one way", []layer{{Tracks: []track{
			{Property: graphicsdriver.MotionScale, Values: []float32{1}}, {Property: graphicsdriver.MotionScaleY, Values: []float32{2}},
		}}}, false},
	}
	for _, tc := range tests {
		if got := graphicsdriver.ValidMotionLayers(tc.layers); got != tc.want {
			t.Errorf("%s: valid = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMotionLayerFromLoop(t *testing.T) {
	now := time.Now()
	sprite := image.NewRGBA(image.Rect(0, 0, 2, 2))
	base := graphicsdriver.NativeLoop{
		ID: 7, Bounds: image.Rect(10, 20, 50, 40), Clip: image.Rect(0, 0, 30, 30), ClipRadius: 3, Scale: 2,
		Color: color.NRGBA{R: 1, G: 2, B: 3, A: 4}, CornerRadius: 5, Period: 2 * time.Second, Phase: 500 * time.Millisecond,
	}

	rotate := base
	rotate.Kind = graphicsdriver.NativeLoopRotate
	rotate.Sprite, rotate.SpriteID = sprite, 9
	l, ok := graphicsdriver.MotionLayerFromLoop(&rotate, now)
	if !ok {
		t.Fatal("a rotating loop made no layer")
	}
	if l.ID != 7 || l.Parent != 0 || l.Frame != rotate.Bounds || l.Clip != rotate.Clip || l.ClipRadius != 3 || l.Scale != 2 {
		t.Errorf("the layer's place: %+v", l)
	}
	// A loop turns about its middle.
	if l.AnchorX != 20 || l.AnchorY != 10 {
		t.Errorf("anchor (%g, %g), want (20, 10)", l.AnchorX, l.AnchorY)
	}
	if c := l.Content; c.Kind != graphicsdriver.MotionSprite || c.Sprite != sprite || c.SpriteID != 9 || c.Color != rotate.Color {
		t.Errorf("content: %+v", c)
	}
	if len(l.Tracks) != 1 {
		t.Fatalf("tracks: %d", len(l.Tracks))
	}
	tr := l.Tracks[0]
	if tr.Property != graphicsdriver.MotionRotate || len(tr.Values) != 2 || tr.Values[0] != 0 || tr.Values[1] != 2*math.Pi {
		t.Errorf("a rotating loop's track: %+v", tr)
	}
	if tr.Duration != 2*time.Second || !math.IsInf(tr.Repeat, 1) || tr.Alternate || !tr.KeepsPhase() {
		t.Errorf("a loop's timing: %+v", tr)
	}
	// Half a second into its period now, it began half a second ago.
	if got := now.Sub(tr.Begin); got != 500*time.Millisecond {
		t.Errorf("began %v ago, want 500ms", got)
	}
	if !graphicsdriver.ValidMotionLayers([]graphicsdriver.MotionLayer{l}) {
		t.Error("the layer of a loop is not valid")
	}

	pulse := base
	pulse.Kind, pulse.MinOpacity = graphicsdriver.NativeLoopPulse, 0.25
	l, _ = graphicsdriver.MotionLayerFromLoop(&pulse, now)
	if c := l.Content; c.Kind != graphicsdriver.MotionRect || c.Color != pulse.Color || c.CornerRadius != 5 {
		t.Errorf("a loop with no sprite: content %+v", c)
	}
	tr = l.Tracks[0]
	if tr.Property != graphicsdriver.MotionOpacity || len(tr.Values) != 3 || tr.Values[0] != 1 || tr.Values[1] != 0.25 || tr.Values[2] != 1 {
		t.Errorf("a pulsing loop's track: %+v", tr)
	}
	if len(tr.Eases) != 2 || tr.Eases[0].Kind != graphicsdriver.MotionBezier || tr.Eases[0] != tr.Eases[1] {
		t.Errorf("a pulsing loop's eases: %+v", tr.Eases)
	}
	pulse.MinOpacity = -3
	if l, _ = graphicsdriver.MotionLayerFromLoop(&pulse, now); l.Tracks[0].Values[1] != 0 {
		t.Errorf("an opacity under 0 pulses to %g", l.Tracks[0].Values[1])
	}

	hop := base
	hop.Kind, hop.HopPx, hop.Phase = graphicsdriver.NativeLoopHop, -12, -time.Second
	l, _ = graphicsdriver.MotionLayerFromLoop(&hop, now)
	tr = l.Tracks[0]
	if tr.Property != graphicsdriver.MotionTranslateY || len(tr.Values) != 3 || tr.Values[1] != -12 {
		t.Errorf("a hopping loop's track: %+v", tr)
	}
	if !tr.Begin.Equal(now) {
		t.Errorf("a phase before zero began %v from now", tr.Begin.Sub(now))
	}

	// A sprite tinted with a clear color shows nothing, as it always has.
	clear := rotate
	clear.Color = color.NRGBA{R: 0xff}
	if l, ok = graphicsdriver.MotionLayerFromLoop(&clear, now); !ok || l.Content.Kind != graphicsdriver.MotionNone {
		t.Errorf("a sprite tinted clear: ok %v, content %+v", ok, l.Content)
	}

	for name, change := range map[string]func(*graphicsdriver.NativeLoop){
		"no bounds":       func(lp *graphicsdriver.NativeLoop) { lp.Bounds = image.Rectangle{} },
		"no period":       func(lp *graphicsdriver.NativeLoop) { lp.Period = 0 },
		"a kind unknown":  func(lp *graphicsdriver.NativeLoop) { lp.Kind = 9 },
		"a period before": func(lp *graphicsdriver.NativeLoop) { lp.Period = -time.Second },
	} {
		lp := rotate
		change(&lp)
		if _, ok := graphicsdriver.MotionLayerFromLoop(&lp, now); ok {
			t.Errorf("a loop with %s made a layer", name)
		}
	}
}

func TestMotionPropertyRest(t *testing.T) {
	for p, want := range map[graphicsdriver.MotionProperty]float32{
		graphicsdriver.MotionOpacity: 1, graphicsdriver.MotionTranslateX: 0, graphicsdriver.MotionTranslateY: 0,
		graphicsdriver.MotionScale: 1, graphicsdriver.MotionScaleX: 1, graphicsdriver.MotionScaleY: 1, graphicsdriver.MotionRotate: 0,
	} {
		if got := p.Rest(); got != want {
			t.Errorf("property %d rests at %g, want %g", p, got, want)
		}
	}
}
