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
	"math/rand/v2"
	"slices"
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
	// flip is a layer of n frames, with tr when there is one.
	flip := func(n int, tr *track) []layer {
		frames := make([]*image.RGBA, n)
		for i := range frames {
			frames[i] = sprite
		}
		l := layer{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: frames}}
		if tr != nil {
			l.Tracks = []track{*tr}
		}
		return []layer{l}
	}
	// 17 frames half a side wide and a quarter high: 16 fill the image, in 2 columns and 8 rows
	// less the pixel around each.
	big := make([]*image.RGBA, 17)
	for i := range big {
		big[i] = &image.RGBA{Rect: image.Rect(0, 0, graphicsdriver.MaxMotionFramesSide/2-2, graphicsdriver.MaxMotionFramesSide/8-2)}
	}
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
		{"a fractional fade", []layer{{ClipFade: graphicsdriver.MotionInsets{Bottom: 1.5}}}, true},
		{"a negative fade", []layer{{ClipFade: graphicsdriver.MotionInsets{Left: -1}}}, false},
		{"a fade without end", []layer{{ClipFade: graphicsdriver.MotionInsets{Top: inf}}}, false},
		{"a fade that is no number", []layer{{ClipFade: graphicsdriver.MotionInsets{Right: nan}}}, false},
		{"a rect", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{A: 0xff}}}}, true},
		{"a sprite", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: sprite}}}, true},
		{"a sprite with no pixels", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite}}}, false},
		{"a sprite with no pixels and only ID", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 3}}}, false},
		{"a sprite with no pixels and only version", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteVersion: 1}}}, false},
		{"a resident sprite ref", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 3, SpriteVersion: 1}}}, true},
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

		{"frames", flip(4, nil), true},
		{"no frames", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames}}}, false},
		{"no frames with only ID", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 3}}}, false},
		{"no frames with only version", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteVersion: 1}}}, false},
		{"a resident flipbook ref", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 3, SpriteVersion: 1}}}, true},
		{"a resident flipbook ref with frame track", []layer{{
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 3, SpriteVersion: 1},
			Tracks:  []track{{Property: graphicsdriver.MotionFrame, Values: []float32{0, 12}, Duration: time.Second, Repeat: math.Inf(1)}},
		}}, true},
		{"a resident flipbook ref with bezier frame track", []layer{{
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 3, SpriteVersion: 1},
			Tracks: []track{{
				Property: graphicsdriver.MotionFrame, Values: []float32{0, 12}, Duration: time.Second,
				Eases: []ease{{Kind: graphicsdriver.MotionBezier, X1: 0.4, X2: 0.6, Y2: 1}},
			}},
		}}, false},
		{"a frame that is not there", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: []*image.RGBA{sprite, nil}}}}, false},
		{"frames of two sizes", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: []*image.RGBA{sprite, image.NewRGBA(image.Rect(0, 0, 2, 3))}}}}, false},
		{"frames of the same size elsewhere", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: []*image.RGBA{sprite, image.NewRGBA(image.Rect(5, 5, 7, 7))}}}}, true},
		{"frames of no pixels, which show nothing", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: []*image.RGBA{{}, {}}}}}, true},
		{"as many frames as there may be", flip(graphicsdriver.MaxMotionFrames, nil), true},
		{"too many frames", flip(graphicsdriver.MaxMotionFrames+1, nil), false},
		{"frames too wide for one image", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: []*image.RGBA{{Rect: image.Rect(0, 0, graphicsdriver.MaxMotionFramesSide-1, 1)}}}}}, false},
		{"frames too many for one image", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: big}}}, false},
		{"frames that fill one image", []layer{{Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, Frames: big[:16]}}}, true},
		{"a track of frames", flip(4, &track{Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second, Repeat: math.Inf(1)}), true},
		{"one frame held", flip(4, &track{Property: graphicsdriver.MotionFrame, Values: []float32{2}}), true},
		{"frames stepped through, there and back", flip(4, &track{
			Property: graphicsdriver.MotionFrame, Values: []float32{0, 3, 1}, Duration: time.Second, Alternate: true,
			Eases: []ease{{Kind: graphicsdriver.MotionStep}, {}},
		}), true},
		{"frames beyond those there are", flip(4, &track{Property: graphicsdriver.MotionFrame, Values: []float32{-5, 90}, Duration: time.Second}), true},
		{"a track of frames with a bezier", flip(4, &track{
			Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second,
			Eases: []ease{{Kind: graphicsdriver.MotionBezier, X1: 0.4, X2: 0.6, Y2: 1}},
		}), false},
		{"a track of frames on a sprite", []layer{{
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: sprite},
			Tracks:  []track{{Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second}},
		}}, false},
		{"a track of frames on a layer with none", []layer{{Tracks: []track{{Property: graphicsdriver.MotionFrame, Values: []float32{1}}}}}, false},
		{"a track that shows more frames in a pass than a track has values", flip(graphicsdriver.MaxMotionFrames, &track{
			Property: graphicsdriver.MotionFrame, Values: []float32{0, graphicsdriver.MaxMotionFrames}, Duration: time.Second,
		}), false},
		{"a track that shows as many", flip(graphicsdriver.MaxMotionFrames, &track{
			Property: graphicsdriver.MotionFrame, Values: []float32{0, graphicsdriver.MaxMotionKeys - 2}, Duration: time.Second,
		}), true},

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
		"no bounds":          func(lp *graphicsdriver.NativeLoop) { lp.Bounds = image.Rectangle{} },
		"no period":          func(lp *graphicsdriver.NativeLoop) { lp.Period = 0 },
		"a kind unknown":     func(lp *graphicsdriver.NativeLoop) { lp.Kind = 9 },
		"a period before":    func(lp *graphicsdriver.NativeLoop) { lp.Period = -time.Second },
		"NaN clip radius":    func(lp *graphicsdriver.NativeLoop) { lp.ClipRadius = float32(math.NaN()) },
		"+Inf clip radius":   func(lp *graphicsdriver.NativeLoop) { lp.ClipRadius = float32(math.Inf(1)) },
		"-Inf clip radius":   func(lp *graphicsdriver.NativeLoop) { lp.ClipRadius = float32(math.Inf(-1)) },
		"NaN corner radius":  func(lp *graphicsdriver.NativeLoop) { lp.CornerRadius = float32(math.NaN()) },
		"+Inf corner radius": func(lp *graphicsdriver.NativeLoop) { lp.CornerRadius = float32(math.Inf(1)) },
		"-Inf corner radius": func(lp *graphicsdriver.NativeLoop) { lp.CornerRadius = float32(math.Inf(-1)) },
		"NaN scale":          func(lp *graphicsdriver.NativeLoop) { lp.Scale = math.NaN() },
		"+Inf scale":         func(lp *graphicsdriver.NativeLoop) { lp.Scale = math.Inf(1) },
		"-Inf scale":         func(lp *graphicsdriver.NativeLoop) { lp.Scale = math.Inf(-1) },
	} {
		lp := rotate
		change(&lp)
		if _, ok := graphicsdriver.MotionLayerFromLoop(&lp, now); ok {
			t.Errorf("a loop with %s made a layer", name)
		}
	}

	if _, ok := graphicsdriver.MotionLayerFromLoop(nil, now); ok {
		t.Error("nil loop made a layer")
	}

	for name, v := range map[string]float32{
		"NaN":  float32(math.NaN()),
		"+Inf": float32(math.Inf(1)),
		"-Inf": float32(math.Inf(-1)),
	} {
		p := pulse
		p.MinOpacity = v
		if _, ok := graphicsdriver.MotionLayerFromLoop(&p, now); ok {
			t.Errorf("pulse loop with %s MinOpacity made a layer", name)
		}
		h := hop
		h.HopPx = v
		if _, ok := graphicsdriver.MotionLayerFromLoop(&h, now); ok {
			t.Errorf("hop loop with %s HopPx made a layer", name)
		}
	}

	// Verify all three valid loop kinds produce layers that satisfy ValidMotionLayers.
	for name, lp := range map[string]graphicsdriver.NativeLoop{
		"rotate": rotate,
		"pulse":  pulse,
		"hop":    hop,
	} {
		layer, ok := graphicsdriver.MotionLayerFromLoop(&lp, now)
		if !ok {
			t.Fatalf("%s loop failed unexpectedly", name)
		}
		if !graphicsdriver.ValidMotionLayers([]graphicsdriver.MotionLayer{layer}) {
			t.Errorf("%s loop produced invalid MotionLayer: %+v", name, layer)
		}
	}
}

func TestMotionPropertyRest(t *testing.T) {
	for p, want := range map[graphicsdriver.MotionProperty]float32{
		graphicsdriver.MotionOpacity: 1, graphicsdriver.MotionTranslateX: 0, graphicsdriver.MotionTranslateY: 0,
		graphicsdriver.MotionScale: 1, graphicsdriver.MotionScaleX: 1, graphicsdriver.MotionScaleY: 1, graphicsdriver.MotionRotate: 0,
		graphicsdriver.MotionFrame: 0,
	} {
		if got := p.Rest(); got != want {
			t.Errorf("property %d rests at %g, want %g", p, got, want)
		}
	}
}

func TestMotionFramesGrid(t *testing.T) {
	for _, tc := range []struct {
		w, h, n          int
		cols, rows       int
		ok               bool
		atlasW, atlasH   int
		lastX, lastY     int
		beyondX, beyondY int
	}{
		{w: 2, h: 2, n: 1, cols: 1, rows: 1, ok: true, atlasW: 4, atlasH: 4, lastX: 1, lastY: 1, beyondX: 1, beyondY: 1},
		// 100 frames of 130 by 50: 7 columns of 132 are 924 wide, 15 rows of 52 are 780 high.
		{w: 130, h: 50, n: 100, cols: 7, rows: 15, ok: true, atlasW: 924, atlasH: 780, lastX: 1*132 + 1, lastY: 14*52 + 1, beyondX: 133, beyondY: 729},
		// Tall frames lie side by side.
		{w: 1, h: 98, n: 5, cols: 5, rows: 1, ok: true, atlasW: 15, atlasH: 100, lastX: 13, lastY: 1, beyondX: 13, beyondY: 1},
		// Wide ones one under another.
		{w: 98, h: 1, n: 5, cols: 1, rows: 5, ok: true, atlasW: 100, atlasH: 15, lastX: 1, lastY: 13, beyondX: 1, beyondY: 13},
		// Too high in the squarest grid, they take the columns there are.
		{w: 4094, h: 1022, n: 16, cols: 2, rows: 8, ok: true, atlasW: 8192, atlasH: 8192, lastX: 4097, lastY: 7*1024 + 1, beyondX: 4097, beyondY: 7169},
		{w: 4094, h: 1022, n: 17},
		{w: graphicsdriver.MaxMotionFramesSide - 1, h: 1, n: 1},
		{w: 1, h: graphicsdriver.MaxMotionFramesSide - 1, n: 1},
		{w: 0, h: 4, n: 1},
		{w: 4, h: 4, n: 0},
		{w: 1, h: 1, n: graphicsdriver.MaxMotionFrames + 1},
	} {
		g, ok := graphicsdriver.MotionFramesGrid(tc.w, tc.h, tc.n)
		if ok != tc.ok {
			t.Errorf("%d frames of %dx%d: ok = %v, want %v", tc.n, tc.w, tc.h, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if g.Cols != tc.cols || g.Rows != tc.rows || g.Count != tc.n || g.W != tc.w || g.H != tc.h {
			t.Errorf("%d frames of %dx%d: grid %+v, want %d columns and %d rows", tc.n, tc.w, tc.h, g, tc.cols, tc.rows)
		}
		if w, h := g.Size(); w != tc.atlasW || h != tc.atlasH {
			t.Errorf("%d frames of %dx%d: image of %dx%d, want %dx%d", tc.n, tc.w, tc.h, w, h, tc.atlasW, tc.atlasH)
		}
		if x, y := g.Origin(tc.n - 1); x != tc.lastX || y != tc.lastY {
			t.Errorf("%d frames of %dx%d: the last is at (%d, %d), want (%d, %d)", tc.n, tc.w, tc.h, x, y, tc.lastX, tc.lastY)
		}
		if x, y := g.Origin(tc.n + 3); x != tc.beyondX || y != tc.beyondY {
			t.Errorf("%d frames of %dx%d: one after the last is at (%d, %d), want the last's (%d, %d)", tc.n, tc.w, tc.h, x, y, tc.beyondX, tc.beyondY)
		}
		if x, y := g.Origin(-2); x != 1 || y != 1 {
			t.Errorf("%d frames of %dx%d: one before the first is at (%d, %d), want (1, 1)", tc.n, tc.w, tc.h, x, y)
		}
	}
}

// TestPackMotionFrames checks that every frame's pixels are where the grid says, whatever the
// frame's own rows are like, and that the pixel around a frame repeats the frame's edge.
func TestPackMotionFrames(t *testing.T) {
	const w, h, n = 3, 2, 5
	frames := make([]*image.RGBA, n)
	for i := range frames {
		// Each frame is part of a larger image, so its rows are wider than it is.
		whole := image.NewRGBA(image.Rect(0, 0, w+4, h+3))
		for j := range whole.Pix {
			whole.Pix[j] = 0xee
		}
		f := whole.SubImage(image.Rect(2, 1, 2+w, 1+h)).(*image.RGBA)
		for y := range h {
			for x := range w {
				f.SetRGBA(2+x, 1+y, color.RGBA{R: uint8(10 * i), G: uint8(x), B: uint8(y), A: 0xff})
			}
		}
		frames[i] = f
	}
	g, ok := graphicsdriver.MotionFramesGrid(w, h, n)
	if !ok {
		t.Fatal("no grid")
	}
	atlas := graphicsdriver.PackMotionFrames(frames, g)
	if aw, ah := g.Size(); atlas.Bounds() != image.Rect(0, 0, aw, ah) {
		t.Fatalf("the image is %v, want %dx%d", atlas.Bounds(), aw, ah)
	}
	clamp := func(v, hi int) int { return min(max(v, 0), hi) }
	for i := range frames {
		x0, y0 := g.Origin(i)
		for y := -1; y <= h; y++ {
			for x := -1; x <= w; x++ {
				want := color.RGBA{R: uint8(10 * i), G: uint8(clamp(x, w-1)), B: uint8(clamp(y, h-1)), A: 0xff}
				if got := atlas.RGBAAt(x0+x, y0+y); got != want {
					t.Errorf("frame %d, pixel (%d, %d): %v, want %v", i, x, y, got, want)
				}
			}
		}
	}
	// The cells no frame is in stay clear.
	if g.Cols*g.Rows > n {
		x0, y0 := (n%g.Cols)*(w+2), (n/g.Cols)*(h+2)
		if got := atlas.RGBAAt(x0+1, y0+1); got != (color.RGBA{}) {
			t.Errorf("the cell after the last frame holds %v", got)
		}
	}
}

// TestMotionFrameKeys checks what a track of MotionFrame shows against the track's own values
// worked out moment by moment.
func TestMotionFrameKeys(t *testing.T) {
	type (
		track = graphicsdriver.MotionTrack
		ease  = graphicsdriver.MotionEase
	)
	step := ease{Kind: graphicsdriver.MotionStep}
	for _, tc := range []struct {
		name   string
		tr     track
		n      int
		values []float32
		times  []float32
	}{
		{"each frame as long as the others", track{Values: []float32{0, 4}}, 4,
			[]float32{0, 1, 2, 3, 3}, []float32{0, 0.25, 0.5, 0.75, 1}},
		{"one frame", track{Values: []float32{2}}, 4, []float32{2}, nil},
		{"one frame, beyond the last", track{Values: []float32{9}}, 4, []float32{3}, nil},
		{"values that stay in one frame", track{Values: []float32{1.2, 1.9, 1.5}}, 4, []float32{1}, nil},
		{"there and back", track{Values: []float32{0, 3, 0}}, 3,
			[]float32{0, 1, 2, 1, 0, 0}, []float32{0, 1.0 / 6, 2.0 / 6, 4.0 / 6, 5.0 / 6, 1}},
		{"backwards", track{Values: []float32{4, 0}}, 4,
			[]float32{3, 2, 1, 0, 0}, []float32{0, 0.25, 0.5, 0.75, 1}},
		{"beyond both ends", track{Values: []float32{-2, 6}}, 4,
			[]float32{0, 1, 2, 3, 3}, []float32{0, 3.0 / 8, 4.0 / 8, 5.0 / 8, 1}},
		{"steps", track{Values: []float32{0, 2, 1}, Eases: []ease{step, step}}, 4,
			[]float32{0, 2, 1, 1}, []float32{0, 0.5, 1 - 1e-6, 1}},
		{"a step to a frame at the very end, taken just short of it", track{Values: []float32{0, 1}, Eases: []ease{step}}, 2,
			[]float32{0, 1, 1}, []float32{0, 1 - 1e-6, 1}},
		{"a frame reached at the very end", track{Values: []float32{0, 1}}, 2,
			[]float32{0, 1, 1}, []float32{0, 1 - 1e-6, 1}},
		{"times of its own", track{Values: []float32{0, 2, 4}, Times: []float32{0, 0.2, 1}}, 4,
			[]float32{0, 1, 2, 3, 3}, []float32{0, 0.1, 0.2, 0.6, 1}},
		{"two values at one time, the later of which shows", track{Values: []float32{0, 0, 3, 3}, Times: []float32{0, 0.5, 0.5, 1}}, 4,
			[]float32{0, 3, 3}, []float32{0, 0.5, 1}},
		{"two values at the start", track{Values: []float32{2, 0, 0}, Times: []float32{0, 0, 1}}, 4, []float32{0}, nil},
	} {
		values, times, ok := graphicsdriver.MotionFrameKeys(&tc.tr, tc.n)
		if !ok {
			t.Errorf("%s: not ok", tc.name)
			continue
		}
		same := len(values) == len(tc.values) && len(times) == len(tc.times)
		for i := 0; same && i < len(values); i++ {
			same = values[i] == tc.values[i] && (times == nil || math.Abs(float64(times[i]-tc.times[i])) < 1e-6)
		}
		if !same {
			t.Errorf("%s: frames %v at %v, want %v at %v", tc.name, values, times, tc.values, tc.times)
		}
	}

	// Tracks made by chance, against the whole part of their values at many moments.
	rnd := rand.New(rand.NewPCG(1, 2))
	for trial := range 400 {
		n := 1 + rnd.IntN(12)
		count := 2 + rnd.IntN(6)
		tr := track{Values: make([]float32, count)}
		for i := range tr.Values {
			// Whole numbers now and then: a value that rests on one is where it goes wrong.
			if rnd.IntN(3) == 0 {
				tr.Values[i] = float32(rnd.IntN(n+4) - 2)
			} else {
				tr.Values[i] = rnd.Float32()*float32(n+4) - 2
			}
		}
		if rnd.IntN(2) == 0 {
			tr.Times = make([]float32, count)
			for i := 1; i < count-1; i++ {
				tr.Times[i] = float32(rnd.IntN(9)) / 8
			}
			tr.Times[count-1] = 1
			slices.Sort(tr.Times)
		}
		if rnd.IntN(2) == 0 {
			tr.Eases = make([]ease, count-1)
			for i := range tr.Eases {
				if rnd.IntN(2) == 0 {
					tr.Eases[i] = step
				}
			}
		}
		values, times, ok := graphicsdriver.MotionFrameKeys(&tr, n)
		if !ok {
			t.Fatalf("trial %d: not ok for %+v", trial, tr)
		}
		for i := 1; i < len(times); i++ {
			if times[i] < times[i-1] {
				t.Fatalf("trial %d: times go back: %v", trial, times)
			}
		}
		if times != nil && (times[0] != 0 || times[len(times)-1] != 1 || len(times) != len(values)) {
			t.Fatalf("trial %d: %d values at times %v", trial, len(values), times)
		}
		for i := 1; i+1 < len(values); i++ {
			if values[i] == values[i-1] {
				t.Fatalf("trial %d: frame %g shows twice in a row: %v", trial, values[i], values)
			}
		}
		at := func(k int) float64 {
			if tr.Times != nil {
				return float64(tr.Times[k])
			}
			return float64(k) / float64(count-1)
		}
		// want is the frame of the track's value at the moment x of a pass.
		want := func(x float64) float32 {
			v := float64(tr.Values[count-1])
			for k := 0; k+1 < count; k++ {
				t0, t1 := at(k), at(k+1)
				if x >= t1 {
					continue
				}
				a, b := float64(tr.Values[k]), float64(tr.Values[k+1])
				v = a
				if tr.Eases == nil || tr.Eases[k].Kind != graphicsdriver.MotionStep {
					v = a + (b-a)*(x-t0)/(t1-t0)
				}
				break
			}
			return float32(min(max(math.Floor(v), 0), float64(n-1)))
		}
		got := func(x float64) float32 {
			if times == nil {
				return values[0]
			}
			f := values[0]
			for i := range times {
				if float64(times[i]) <= x {
					f = values[i]
				}
			}
			return f
		}
		// Moments away from where a frame gives way to the next, which is where the two may
		// differ by the least there is.
		for s := range 2000 {
			x := (float64(s) + 0.5) / 2000
			near := false
			for _, at := range times {
				if math.Abs(float64(at)-x) < 2e-6 {
					near = true
				}
			}
			if near || x > 1-3e-6 {
				continue
			}
			w := want(x)
			// A value that rests on a whole number is the frame on either side of it.
			if g := got(x); g != w && want(x-1e-6) != g && want(x+1e-6) != g {
				t.Fatalf("trial %d: at %g of a pass frame %g shows, want %g; track %+v of %d frames gives %v at %v", trial, x, g, w, tr, n, values, times)
			}
		}
	}

	if _, _, ok := graphicsdriver.MotionFrameKeys(&track{Values: []float32{0, 4096}}, 4096); ok {
		t.Error("a track of more frames in a pass than a track has values: ok")
	}
	if _, _, ok := graphicsdriver.MotionFrameKeys(&track{}, 4); ok {
		t.Error("a track of no values: ok")
	}

	// AppendMotionFrameKeys allocates nothing once its scratch buffers have capacity.
	tr := track{Values: []float32{0, 24}, Duration: time.Second, Repeat: math.Inf(1)}
	var vals, times []float32
	var ats []float64
	vals, times, ats, _, _, ok := graphicsdriver.AppendMotionFrameKeys(vals, times, ats, &tr, 24)
	if !ok {
		t.Fatal("AppendMotionFrameKeys failed")
	}
	allocs := testing.AllocsPerRun(100, func() {
		var v, tm []float32
		vals, times, ats, v, tm, ok = graphicsdriver.AppendMotionFrameKeys(vals[:0], times[:0], ats[:0], &tr, 24)
		if !ok || len(v) != 25 || len(tm) != 25 {
			t.Fatalf("unexpected AppendMotionFrameKeys result: ok=%v len(v)=%d len(tm)=%d", ok, len(v), len(tm))
		}
	})
	if allocs != 0 {
		t.Errorf("AppendMotionFrameKeys steady-state allocs = %v, want 0", allocs)
	}
}
