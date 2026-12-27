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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"errors"
	"image"
	"image/color"
	"math"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func testMotionLayers() []graphicsdriver.MotionLayer {
	sprite := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range sprite.Pix {
		sprite.Pix[i] = 0xff
	}
	return []graphicsdriver.MotionLayer{
		{ID: 1, Frame: image.Rect(10, 10, 10, 10), Scale: 2, Tracks: []graphicsdriver.MotionTrack{
			{Property: graphicsdriver.MotionRotate, Values: []float32{0, math.Pi}, Duration: time.Second, Repeat: math.Inf(1)},
			{Property: graphicsdriver.MotionTranslateX, Values: []float32{12}},
		}},
		{ID: 2, Parent: 1, Frame: image.Rect(0, 0, 16, 16), Scale: 2, AnchorX: 8, AnchorY: 8,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 9, SpriteVersion: 1, Sprite: sprite}},
		{Frame: image.Rect(20, 0, 36, 16), Scale: 2,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 255, A: 255}}},
	}
}

// A surface of a backend that shows no motion layers says so and takes none.
func TestSurfaceMotionUnsupportedOnNullBackend(t *testing.T) {
	g := newTestGraphics(t, Options{})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if g.Caps().Backend != BackendNull {
		t.Skip("a synthetic view handle is for the null backend only")
	}
	surf, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(0x1234),
	})
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	s := surf.(graphicsdriver.MotionSurface)
	if caps := s.MotionCaps(); caps != (graphicsdriver.MotionCaps{}) {
		t.Errorf("MotionCaps() = %+v on the null backend", caps)
	}
	if s.HasMotionSprite(9, 1) {
		t.Error("HasMotionSprite() = true on the null backend")
	}
	for _, commit := range []graphicsdriver.MotionCommit{graphicsdriver.MotionWithFrame, graphicsdriver.MotionNow} {
		if s.SetMotionLayers(testMotionLayers(), commit) {
			t.Errorf("SetMotionLayers(%v) = true on the null backend", commit)
		}
		if s.SetMotionLayers(nil, commit) {
			t.Errorf("SetMotionLayers(nil, %v) = true on the null backend", commit)
		}
	}
}

// A driver library built before motion layers were added still loads, and its surfaces show
// none; one with only one of the two functions is taken as having neither. Its loops are not
// touched by that.
func TestLibraryWithoutMotionLoads(t *testing.T) {
	origOpen, origLookup, origClose, origVersion := openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn
	defer func() {
		openLibraryHandleFn, lookupLibrarySymbolFn, closeLibraryFn, callABIVersionFn = origOpen, origLookup, origClose, origVersion
	}()
	openLibraryHandleFn = func(path string) (string, uintptr, error) { return path, 0xD00D, nil }
	callABIVersionFn = func(uintptr) uint32 { return DriverABIVersion }
	closed := false
	closeLibraryFn = func(uintptr) { closed = true }

	for _, c := range []struct {
		caps, set bool
	}{{false, false}, {true, false}, {false, true}, {true, true}} {
		lookupLibrarySymbolFn = func(_ uintptr, name string) (uintptr, error) {
			if (name == "ggfx_surface_motion_caps" && !c.caps) || (name == "ggfx_surface_set_motion_layers" && !c.set) {
				return 0, errors.New("symbol not found: " + name)
			}
			return 0x1000, nil
		}
		lib, err := openAndVerifyLibrary("/nonexistent/fake.so")
		if err != nil || closed {
			t.Fatalf("%+v: openAndVerifyLibrary = %v, closed = %v", c, err, closed)
		}
		want := c.caps && c.set
		if got := lib.fnSurfaceSetMotionLayers != 0; got != want {
			t.Errorf("%+v: ggfx_surface_set_motion_layers resolved = %v, want %v", c, got, want)
		}
		if got := lib.fnSurfaceMotionCaps != 0; got != want {
			t.Errorf("%+v: ggfx_surface_motion_caps resolved = %v, want %v", c, got, want)
		}
		if lib.fnSurfaceSetLoops == 0 || lib.fnSurfaceSupportsLoops == 0 {
			t.Errorf("%+v: the loops of a library without motion layers were not resolved", c)
		}
	}

	// Such a library's surfaces show no motion layers, and nothing is called.
	s := &Surface{g: &Graphics{lib: &library{}, dev: 1}}
	if caps := s.MotionCaps(); caps != (graphicsdriver.MotionCaps{}) {
		t.Errorf("MotionCaps() = %+v with a library that has no motion layers", caps)
	}
	if s.SetMotionLayers(testMotionLayers(), graphicsdriver.MotionNow) {
		t.Error("SetMotionLayers() = true with a library that has no motion layers")
	}
	if s.HasMotionSprite(9, 1) {
		t.Error("HasMotionSprite() = true with a library that has no resident sprite symbols")
	}
}

// TestSurfaceResidentMotionEncoding verifies encoding and gating of GPU-resident sprite and
// flip-book references (Sprite == nil / len(Frames) == 0 with non-zero SpriteID & SpriteVersion),
// HasMotionSprite forwarding, and scratch pointer clearing after SetMotionLayers returns.
func TestSurfaceResidentMotionEncoding(t *testing.T) {
	var (
		setCalls   int
		lastLayers []motionLayerWithFade
		lastTracks [][]MotionTrack
		lastValues [][][]float32
		hasResp    = map[[2]uint64]bool{{10, 1}: true, {20, 2}: true}
		framesResp = map[[3]uint64]uint32{{20, 2, 0}: 4, {20, 2, 0xffffffff}: 4}
		nativeCaps = uintptr(MotionCapsTracks | MotionCapsCommitNow | MotionCapsFrames | MotionCapsClipFade | MotionCapsResidentSprites)
		nativeStat = uintptr(StatusOK)
	)
	fnCaps := purego.NewCallback(func(dev, surface uintptr) uintptr { return nativeCaps })
	fnHas := purego.NewCallback(func(dev, surface, id, ver uintptr) uintptr {
		if hasResp[[2]uint64{uint64(id), uint64(ver)}] {
			return 1
		}
		return 0
	})
	fnFrames := purego.NewCallback(func(dev, surface, id, ver, rgba uintptr) uintptr {
		return uintptr(framesResp[[3]uint64{uint64(id), uint64(ver), uint64(rgba)}])
	})
	fnSet := purego.NewCallback(func(dev, surface uintptr, layers *motionLayerWithFade, count, layerSize, trackSize, flags uintptr) uintptr {
		setCalls++
		lastLayers = append(lastLayers[:0], unsafe.Slice(layers, count)...)
		lastTracks = lastTracks[:0]
		lastValues = lastValues[:0]
		for i := range lastLayers {
			l := &lastLayers[i].MotionLayer
			var ts []MotionTrack
			var vs [][]float32
			if l.TrackCount > 0 {
				ts = append(ts, unsafe.Slice((*MotionTrack)(l.Tracks), l.TrackCount)...)
				for j := range ts {
					vs = append(vs, append([]float32(nil), unsafe.Slice((*float32)(ts[j].Values), ts[j].Count)...))
				}
			}
			lastTracks = append(lastTracks, ts)
			lastValues = append(lastValues, vs)
		}
		return nativeStat
	})
	s := &Surface{
		g: &Graphics{lib: &library{
			fnSurfaceMotionCaps:        fnCaps,
			fnSurfaceSetMotionLayers:   fnSet,
			fnSurfaceHasMotionSprite:   fnHas,
			fnSurfaceMotionFramesCount: fnFrames,
		}, dev: 1},
		id: 7,
	}

	wantCaps := graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, Frames: true, ClipFade: true, ResidentSprites: true}
	if got := s.MotionCaps(); got != wantCaps {
		t.Fatalf("MotionCaps() = %+v, want %+v", got, wantCaps)
	}
	if !s.HasMotionSprite(10, 1) || !s.HasMotionSprite(20, 2) || s.HasMotionSprite(10, 2) || s.HasMotionSprite(0, 1) || s.HasMotionSprite(10, 0) {
		t.Fatal("HasMotionSprite returned unexpected residency")
	}

	layers := []graphicsdriver.MotionLayer{
		{
			ID: 1, Frame: image.Rect(0, 0, 16, 16), Scale: 2,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 10, SpriteVersion: 1},
		},
		{
			ID: 2, Frame: image.Rect(20, 0, 36, 16), Scale: 2,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: 20, SpriteVersion: 2},
			Tracks:  []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionFrame, Values: []float32{0, 4}, Duration: time.Second, Repeat: math.Inf(1)}},
		},
	}
	if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers with resident refs = false")
	}
	if setCalls != 1 || len(lastLayers) != 2 {
		t.Fatalf("setCalls=%d layers=%d", setCalls, len(lastLayers))
	}
	sp := lastLayers[0].MotionLayer
	if sp.Content != MotionContentSprite || sp.SpriteID != 10 || sp.SpriteVersion != 1 || sp.Sprite != nil || sp.SpriteWidth != 0 || sp.SpriteHeight != 0 {
		t.Errorf("encoded resident sprite = %+v", sp)
	}
	bk := lastLayers[1].MotionLayer
	if bk.Content != MotionContentFrames || bk.SpriteID != 20 || bk.SpriteVersion != 2 || bk.Sprite != nil || bk.SpriteWidth != 0 || bk.SpriteHeight != 0 || bk.SpriteStride != 4 {
		t.Errorf("encoded resident flipbook = %+v", bk)
	}
	if len(lastValues[1]) != 1 || !equalFloats(lastValues[1][0], []float32{0, 1, 2, 3, 3}) {
		t.Errorf("encoded resident flipbook frame values = %v", lastValues[1])
	}

	// Verify scratch slices hold zero retained pointers after SetMotionLayers returns.
	sc := &s.motionScratch
	for i := range cap(sc.extended) {
		el := sc.extended[:cap(sc.extended)][i]
		if el.Sprite != nil || el.Tracks != nil {
			t.Fatalf("motionScratch.extended[%d] retained pointers after reset: %+v", i, el)
		}
	}
	for i := range cap(sc.tracks) {
		tr := sc.tracks[:cap(sc.tracks)][i]
		if tr.Values != nil || tr.Times != nil || tr.Eases != nil {
			t.Fatalf("motionScratch.tracks[%d] retained pointers after reset: %+v", i, tr)
		}
	}

	// Resident flipbook with missing frame count fails before calling native set.
	setCalls = 0
	missing := layers[1]
	missing.Content.SpriteVersion = 99
	if s.SetMotionLayers([]graphicsdriver.MotionLayer{missing}, graphicsdriver.MotionNow) || setCalls != 0 {
		t.Errorf("missing resident flipbook called native set (%d times)", setCalls)
	}

	// Driver without MotionCapsResidentSprites refuses resident refs before calling native set.
	nativeCaps = uintptr(MotionCapsTracks | MotionCapsCommitNow | MotionCapsFrames | MotionCapsClipFade)
	if s.MotionCaps().ResidentSprites {
		t.Error("ResidentSprites = true when native bit unset")
	}
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow) || setCalls != 0 {
		t.Errorf("resident refs sent to driver without MotionCapsResidentSprites (%d calls)", setCalls)
	}
}

// What the native driver is handed for motion layers: every field, the pixels of a sprite
// that is a part of a larger image, a start as its distance from now, and nothing at all for
// layers that are not well formed.
func TestSurfaceSetMotionLayersEncoding(t *testing.T) {
	type call struct {
		dev, surface, count, layerSize, trackSize, flags uintptr
		layers                                           []MotionLayer
		tracks                                           [][]MotionTrack
		values, times                                    [][][]float32
		eases                                            [][][]MotionEase
		sprites                                          [][]byte
	}
	var calls []call
	status := uintptr(StatusOK)
	fnSet := purego.NewCallback(func(dev, surface uintptr, layers *MotionLayer, count, layerSize, trackSize, flags uintptr) uintptr {
		c := call{dev: dev, surface: surface, count: count, layerSize: layerSize, trackSize: trackSize, flags: flags}
		// What is pointed at is only good until this returns: copy all of it.
		if count > 0 {
			c.layers = append(c.layers, unsafe.Slice(layers, count)...)
		}
		for i := range c.layers {
			l := &c.layers[i]
			var tracks []MotionTrack
			if l.TrackCount > 0 {
				tracks = append(tracks, unsafe.Slice((*MotionTrack)(l.Tracks), l.TrackCount)...)
			}
			var values, times [][]float32
			var eases [][]MotionEase
			for j := range tracks {
				tr := &tracks[j]
				values = append(values, append([]float32(nil), unsafe.Slice((*float32)(tr.Values), tr.Count)...))
				var ts []float32
				if tr.Times != nil {
					ts = append(ts, unsafe.Slice((*float32)(tr.Times), tr.Count)...)
				}
				times = append(times, ts)
				var es []MotionEase
				if tr.Eases != nil {
					es = append(es, unsafe.Slice((*MotionEase)(tr.Eases), tr.Count-1)...)
				}
				eases = append(eases, es)
			}
			c.tracks = append(c.tracks, tracks)
			c.values = append(c.values, values)
			c.times = append(c.times, times)
			c.eases = append(c.eases, eases)
			var pix []byte
			if l.Sprite != nil {
				n := int(l.SpriteHeight-1)*int(l.SpriteStride) + int(l.SpriteWidth)*4
				pix = append(pix, unsafe.Slice((*byte)(l.Sprite), n)...)
			}
			c.sprites = append(c.sprites, pix)
		}
		calls = append(calls, c)
		return status
	})
	caps := uintptr(0)
	fnCaps := purego.NewCallback(func(dev, surface uintptr) uintptr {
		if dev != 1 || surface != 7 {
			t.Errorf("ggfx_surface_motion_caps(%d, %d), want (1, 7)", dev, surface)
		}
		return caps
	})
	s := &Surface{g: &Graphics{lib: &library{fnSurfaceMotionCaps: fnCaps, fnSurfaceSetMotionLayers: fnSet}, dev: 1}, id: 7}

	for _, c := range []struct {
		native uint32
		want   graphicsdriver.MotionCaps
	}{
		{0, graphicsdriver.MotionCaps{}},
		{MotionCapsTracks, graphicsdriver.MotionCaps{Tracks: true}},
		{MotionCapsImages, graphicsdriver.MotionCaps{Images: true}},
		{MotionCapsClipFade, graphicsdriver.MotionCaps{ClipFade: true}},
		{MotionCapsCommitNow, graphicsdriver.MotionCaps{CommitNow: true}},
		// Bits this side does not know are no capability of it.
		{MotionCapsTracks | MotionCapsCommitNow | 1<<7, graphicsdriver.MotionCaps{Tracks: true, CommitNow: true}},
	} {
		caps = uintptr(c.native)
		if got := s.MotionCaps(); got != c.want {
			t.Errorf("MotionCaps() with %#x = %+v, want %+v", c.native, got, c.want)
		}
	}

	// A library without clip fades must never receive a silently unfaded layer.
	faded := []graphicsdriver.MotionLayer{{ClipFade: graphicsdriver.MotionInsets{Top: 10}}}
	if s.SetMotionLayers(faded, graphicsdriver.MotionNow) || len(calls) != 0 {
		t.Fatal("sent faded layers to an older driver")
	}

	// A sprite that is a part of a larger image, each of whose pixels says where it is.
	whole := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			whole.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 7, A: 255})
		}
	}
	part := whole.SubImage(image.Rect(3, 5, 9, 16)).(*image.RGBA)
	loop, ok := graphicsdriver.MotionLayerFromLoop(&graphicsdriver.NativeLoop{
		ID: 4, Bounds: image.Rect(0, 0, 8, 8), Scale: 1, Kind: graphicsdriver.NativeLoopRotate, Period: 2 * time.Second,
	}, time.Now())
	if !ok {
		t.Fatal("MotionLayerFromLoop: no layer")
	}
	layers := []graphicsdriver.MotionLayer{
		{ID: 1, Frame: image.Rect(10, 20, 10, 20), Scale: 2, AnchorX: -3, AnchorY: 4.5, Tracks: []graphicsdriver.MotionTrack{
			{
				Property: graphicsdriver.MotionOpacity,
				Values:   []float32{1, 0.25, 1},
				Times:    []float32{0, 0.75, 1},
				Eases: []graphicsdriver.MotionEase{
					{Kind: graphicsdriver.MotionStep},
					{Kind: graphicsdriver.MotionBezier, X1: 0.1, Y1: 0.2, X2: 0.3, Y2: 0.4},
				},
				Duration: 1500 * time.Millisecond, Repeat: 3.5, Alternate: true, Hold: true,
				Begin: time.Now().Add(-250 * time.Millisecond),
			},
			{Property: graphicsdriver.MotionRotate, Values: []float32{0, 1}, Duration: time.Second, Repeat: math.Inf(1)},
			// One value is no motion: what would say how it moves is not sent.
			{Property: graphicsdriver.MotionTranslateY, Values: []float32{-6}, Duration: time.Second, Alternate: true, Hold: true, Begin: time.Now()},
		}},
		{
			ID: 2, Parent: 1, Frame: image.Rect(-4, -2, 8, 20), Clip: image.Rect(0, 0, 30, 40), ClipRadius: 5, Scale: 1.5,
			Content: graphicsdriver.MotionContent{
				Kind: graphicsdriver.MotionSprite, Color: color.NRGBA{R: 1, G: 2, B: 3, A: 4},
				SpriteID: 11, SpriteVersion: 12, Sprite: part,
			},
		},
		{
			Frame: image.Rect(0, 0, 8, 8), Scale: 1,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 9, G: 8, B: 7, A: 6}, CornerRadius: 2.5},
		},
		// A sprite with no pixels shows nothing, and is no reason to refuse the others.
		{Frame: image.Rect(0, 0, 8, 8), Scale: 1, Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 5, Sprite: image.NewRGBA(image.Rectangle{})}},
		{Frame: image.Rect(0, 0, 8, 8), Scale: 1, Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, Sprite: &image.RGBA{Stride: 16, Rect: image.Rect(0, 0, 4, 4), Pix: make([]byte, 60)}}},
		loop,
	}
	if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers() = false")
	}
	if len(calls) != 1 {
		t.Fatalf("the native driver was called %d times, want 1", len(calls))
	}
	c := calls[0]
	if c.dev != 1 || c.surface != 7 || c.count != 6 || c.layerSize != 128 || c.trackSize != 56 || c.flags != uintptr(MotionCommitNow) {
		t.Fatalf("call = dev %d surface %d count %d sizes %d, %d flags %#x", c.dev, c.surface, c.count, c.layerSize, c.trackSize, c.flags)
	}

	group := c.layers[0]
	group.Tracks = nil
	if want := (MotionLayer{ID: 1, Frame: Rect{X0: 10, Y0: 20, X1: 10, Y1: 20}, Scale: 2, AnchorX: -3, AnchorY: 4.5, TrackCount: 3}); group != want {
		t.Errorf("the group = %+v\nwant %+v", group, want)
	}
	if len(c.tracks[0]) != 3 {
		t.Fatalf("the group has %d tracks, want 3", len(c.tracks[0]))
	}
	fade := c.tracks[0][0]
	if fade.Property != MotionOpacity || fade.Count != 3 || fade.Flags != MotionTrackAlternate|MotionTrackHold ||
		fade.DurationNs != 1_500_000_000 || fade.Repeat != 3.5 || fade.Reserved != 0 {
		t.Errorf("the fade = %+v", fade)
	}
	// It began a quarter of a second ago, by the clock of this side at the call.
	if d := time.Duration(fade.BeginNs); d > -250*time.Millisecond || d < -2*time.Second {
		t.Errorf("the fade begins %v from the call, want 250ms before it", d)
	}
	if got, want := c.values[0][0], []float32{1, 0.25, 1}; !equalFloats(got, want) {
		t.Errorf("the fade's values = %v, want %v", got, want)
	}
	if got, want := c.times[0][0], []float32{0, 0.75, 1}; !equalFloats(got, want) {
		t.Errorf("the fade's times = %v, want %v", got, want)
	}
	if got := c.eases[0][0]; len(got) != 2 || got[0] != (MotionEase{Kind: MotionEaseStep}) ||
		got[1] != (MotionEase{Kind: MotionEaseBezier, X1: 0.1, Y1: 0.2, X2: 0.3, Y2: 0.4}) {
		t.Errorf("the fade's eases = %+v", got)
	}
	turn := c.tracks[0][1]
	if turn.Property != MotionRotate || turn.Count != 2 || turn.Flags != 0 || turn.DurationNs != 1_000_000_000 ||
		!math.IsInf(turn.Repeat, 1) || turn.BeginNs != 0 || turn.Times != nil || turn.Eases != nil {
		t.Errorf("the turn = %+v", turn)
	}
	still := c.tracks[0][2]
	still.Values = nil
	if want := (MotionTrack{Count: 1, Property: MotionTranslateY}); still != want {
		t.Errorf("the track of one value = %+v, want %+v", still, want)
	}
	if got := c.values[0][2]; len(got) != 1 || got[0] != -6 {
		t.Errorf("the one value = %v, want -6", got)
	}

	sprite := c.layers[1]
	sprite.Sprite = nil
	if want := (MotionLayer{
		ID: 2, Parent: 1, Frame: Rect{X0: -4, Y0: -2, X1: 8, Y1: 20}, Clip: Rect{X1: 30, Y1: 40}, Scale: 1.5, ClipRadius: 5,
		Color: [4]uint8{1, 2, 3, 4}, Content: MotionContentSprite, SpriteID: 11, SpriteVersion: 12,
		SpriteWidth: 6, SpriteHeight: 11, SpriteStride: 64,
	}); sprite != want {
		t.Errorf("the sprite = %+v\nwant %+v", sprite, want)
	}
	// Its pixels start at the part's first, (3, 5) of the whole, and end at its last.
	pix := c.sprites[1]
	if len(pix) != 10*64+6*4 {
		t.Fatalf("the sprite has %d bytes, want %d", len(pix), 10*64+6*4)
	}
	if pix[0] != 3 || pix[1] != 5 || pix[len(pix)-4] != 8 || pix[len(pix)-3] != 15 {
		t.Errorf("the sprite's pixels are from (%d, %d) to (%d, %d), want from (3, 5) to (8, 15)", pix[0], pix[1], pix[len(pix)-4], pix[len(pix)-3])
	}

	if want := (MotionLayer{Frame: Rect{X1: 8, Y1: 8}, Scale: 1, CornerRadius: 2.5, Color: [4]uint8{9, 8, 7, 6}, Content: MotionContentRect}); c.layers[2] != want {
		t.Errorf("the rectangle = %+v\nwant %+v", c.layers[2], want)
	}
	// A sprite with no pixels keeps its place in the list, with nothing to show.
	for i, want := range []MotionLayer{{Frame: Rect{X1: 8, Y1: 8}, Scale: 1}, {Frame: Rect{X1: 8, Y1: 8}, Scale: 1}} {
		if got := c.layers[3+i]; got != want {
			t.Errorf("sprite %d with no pixels = %+v\nwant %+v", i, got, want)
		}
	}
	// A loop's track goes on whenever it is set again.
	if got := c.tracks[5]; len(got) != 1 || got[0].Flags&MotionTrackKeepPhase == 0 || got[0].Property != MotionRotate || got[0].DurationNs != 2_000_000_000 {
		t.Errorf("the loop's tracks = %+v", got)
	}

	// No layers, with the next frame.
	calls = nil
	if !s.SetMotionLayers(nil, graphicsdriver.MotionWithFrame) {
		t.Error("SetMotionLayers(nil) = false")
	}
	if len(calls) != 1 || calls[0].count != 0 || calls[0].flags != 0 || calls[0].layerSize != 128 || calls[0].trackSize != 56 {
		t.Errorf("no layers: calls = %+v", calls)
	}

	// What the driver refuses is refused.
	calls = nil
	status = uintptr(uint32(int32(StatusErrUnsupported)))
	if s.SetMotionLayers(layers, graphicsdriver.MotionWithFrame) {
		t.Error("SetMotionLayers() = true though the driver refused")
	}
	if len(calls) != 1 {
		t.Errorf("the driver was asked %d times, want 1", len(calls))
	}
	status = uintptr(StatusOK)

	// Layers that are not well formed, an image, and a commit there is none of never reach it.
	calls = nil
	for name, bad := range map[string][]graphicsdriver.MotionLayer{
		"an ID twice":  {{ID: 1, Scale: 1}, {ID: 1, Scale: 1}},
		"no parent":    {{ID: 1, Parent: 2, Scale: 1}},
		"a bad track":  {{Scale: 1, Tracks: []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionOpacity, Values: []float32{0, 1}}}}},
		"no sprite":    {{Scale: 1, Frame: image.Rect(0, 0, 8, 8), Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: 3}}},
		"an image":     {{Scale: 1, Frame: image.Rect(0, 0, 8, 8), Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionImage}}},
		"unknown kind": {{Scale: 1, Frame: image.Rect(0, 0, 8, 8), Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionImage + 1}}},
	} {
		if s.SetMotionLayers(bad, graphicsdriver.MotionNow) {
			t.Errorf("%s: SetMotionLayers() = true", name)
		}
	}
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow+1) {
		t.Error("SetMotionLayers() = true for a commit there is none of")
	}
	if len(calls) != 0 {
		t.Errorf("the driver was handed %d sets of layers it should never see", len(calls))
	}

	// A disposed surface and a closed device take none.
	s.disposed.Store(true)
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow) || s.MotionCaps() != (graphicsdriver.MotionCaps{}) {
		t.Error("a disposed surface takes motion layers")
	}
	s.disposed.Store(false)
	s.g.closed.Store(true)
	if s.SetMotionLayers(layers, graphicsdriver.MotionNow) || s.MotionCaps() != (graphicsdriver.MotionCaps{}) {
		t.Error("a closed device's surface takes motion layers")
	}
	if len(calls) != 0 {
		t.Errorf("the driver was called %d times for a surface that is gone", len(calls))
	}
}

func equalFloats(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// What the native driver is handed for a flip book: its frames one by one, each where its own
// pixels start, and for its track the frames a pass shows and when, not the values they are the
// whole parts of. A library from before flip books is handed none.
func TestSurfaceSetMotionFramesEncoding(t *testing.T) {
	type call struct {
		layers []MotionLayer
		tracks [][]MotionTrack
		values [][][]float32
		times  [][][]float32
		// frames are the first pixel of every frame of a layer, and strides their rows' lengths.
		frames  [][][4]byte
		strides [][]uint32
	}
	var calls []call
	fnSet := purego.NewCallback(func(dev, surface uintptr, layers *MotionLayer, count, layerSize, trackSize, flags uintptr) uintptr {
		var c call
		c.layers = append(c.layers, unsafe.Slice(layers, count)...)
		for i := range c.layers {
			l := &c.layers[i]
			var tracks []MotionTrack
			if l.TrackCount > 0 {
				tracks = append(tracks, unsafe.Slice((*MotionTrack)(l.Tracks), l.TrackCount)...)
			}
			var values, times [][]float32
			for j := range tracks {
				tr := &tracks[j]
				values = append(values, append([]float32(nil), unsafe.Slice((*float32)(tr.Values), tr.Count)...))
				var ts []float32
				if tr.Times != nil {
					ts = append(ts, unsafe.Slice((*float32)(tr.Times), tr.Count)...)
				}
				times = append(times, ts)
			}
			c.tracks = append(c.tracks, tracks)
			c.values = append(c.values, values)
			c.times = append(c.times, times)
			var first [][4]byte
			var strides []uint32
			if l.Content == MotionContentFrames {
				for _, f := range unsafe.Slice((*MotionFramePixels)(l.Sprite), l.SpriteStride) {
					first = append(first, *(*[4]byte)(f.Pixels))
					strides = append(strides, f.Stride)
				}
			}
			c.frames = append(c.frames, first)
			c.strides = append(c.strides, strides)
		}
		calls = append(calls, c)
		return uintptr(StatusOK)
	})
	caps := uintptr(MotionCapsTracks | MotionCapsCommitNow | MotionCapsFrames)
	fnCaps := purego.NewCallback(func(dev, surface uintptr) uintptr { return caps })
	s := &Surface{g: &Graphics{lib: &library{fnSurfaceMotionCaps: fnCaps, fnSurfaceSetMotionLayers: fnSet}, dev: 1}, id: 7}

	if got, want := s.MotionCaps(), (graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, Frames: true}); got != want {
		t.Errorf("MotionCaps() = %+v, want %+v", got, want)
	}

	// Three frames of 4 by 2, parts of larger images each of whose pixels says where it is.
	frames := make([]*image.RGBA, 3)
	for i := range frames {
		whole := image.NewRGBA(image.Rect(0, 0, 8+i, 6))
		for y := range 6 {
			for x := range 8 + i {
				whole.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(i), A: 255})
			}
		}
		frames[i] = whole.SubImage(image.Rect(1+i, 2, 5+i, 4)).(*image.RGBA)
	}
	book := graphicsdriver.MotionLayer{
		ID: 3, Frame: image.Rect(0, 0, 8, 4), Scale: 2,
		Content: graphicsdriver.MotionContent{
			Kind: graphicsdriver.MotionFrames, Frames: frames, SpriteID: 21, SpriteVersion: 2, Color: color.NRGBA{R: 1, G: 2, B: 3, A: 4},
		},
		Tracks: []graphicsdriver.MotionTrack{
			{
				Property: graphicsdriver.MotionFrame, Values: []float32{0, 3}, Duration: 3 * time.Second, Repeat: math.Inf(1),
				Hold: true, Begin: time.Now().Add(-100 * time.Millisecond),
			},
			{Property: graphicsdriver.MotionOpacity, Values: []float32{0.5}},
		},
	}
	held := book
	held.ID = 4
	held.Tracks = []graphicsdriver.MotionTrack{{Property: graphicsdriver.MotionFrame, Values: []float32{9}}}
	// Frames without their pixels show nothing, and have no frame for a track to say.
	bare := book
	bare.ID = 5
	bare.Content.Frames = []*image.RGBA{frames[0], {Rect: image.Rect(0, 0, 4, 2), Stride: 16}, frames[2]}
	if !s.SetMotionLayers([]graphicsdriver.MotionLayer{book, held, bare}, graphicsdriver.MotionNow) {
		t.Fatal("SetMotionLayers() = false")
	}
	if len(calls) != 1 {
		t.Fatalf("the native driver was called %d times, want 1", len(calls))
	}
	c := calls[0]
	got := c.layers[0]
	got.Sprite, got.Tracks = nil, nil
	if want := (MotionLayer{
		ID: 3, Frame: Rect{X1: 8, Y1: 4}, Scale: 2, Color: [4]uint8{1, 2, 3, 4}, Content: MotionContentFrames,
		SpriteID: 21, SpriteVersion: 2, SpriteWidth: 4, SpriteHeight: 2, SpriteStride: 3, TrackCount: 2,
	}); got != want {
		t.Errorf("the flip book = %+v\nwant %+v", got, want)
	}
	for i, first := range c.frames[0] {
		// Frame i starts at (1+i, 2) of its image, whose rows are 8+i pixels.
		if want := [4]byte{uint8(1 + i), 2, uint8(i), 255}; first != want {
			t.Errorf("frame %d starts with %v, want %v", i, first, want)
		}
		if got, want := c.strides[0][i], uint32(4*(8+i)); got != want {
			t.Errorf("frame %d has rows of %d bytes, want %d", i, got, want)
		}
	}
	flip := c.tracks[0][0]
	if flip.Property != MotionFrame || flip.Count != 4 || flip.Flags != MotionTrackHold || flip.Eases != nil ||
		flip.DurationNs != 3_000_000_000 || !math.IsInf(flip.Repeat, 1) {
		t.Errorf("the track of frames = %+v", flip)
	}
	if d := time.Duration(flip.BeginNs); d > -100*time.Millisecond || d < -2*time.Second {
		t.Errorf("the track of frames begins %v from the call, want 100ms before it", d)
	}
	if got, want := c.values[0][0], []float32{0, 1, 2, 2}; !equalFloats(got, want) {
		t.Errorf("the frames a pass shows = %v, want %v", got, want)
	}
	if got, want := c.times[0][0], []float32{0, 1.0 / 3, 2.0 / 3, 1}; !equalFloats(got, want) {
		t.Errorf("when they show = %v, want %v", got, want)
	}
	if fade := c.tracks[0][1]; fade.Property != MotionOpacity || fade.Count != 1 || c.values[0][1][0] != 0.5 {
		t.Errorf("the track beside the frames = %+v with %v", fade, c.values[0][1])
	}

	// A frame beyond the last is the last.
	if len(c.tracks[1]) != 1 || c.tracks[1][0].Property != MotionFrame || c.tracks[1][0].Count != 1 || c.values[1][0][0] != 2 {
		t.Errorf("the track of one frame = %+v with %v", c.tracks[1], c.values[1])
	}

	none := c.layers[2]
	none.Tracks = nil
	if want := (MotionLayer{ID: 5, Frame: Rect{X1: 8, Y1: 4}, Scale: 2, Color: [4]uint8{1, 2, 3, 4}, TrackCount: 1}); none != want {
		t.Errorf("frames without their pixels = %+v\nwant %+v", none, want)
	}
	if len(c.tracks[2]) != 1 || c.tracks[2][0].Property != MotionOpacity {
		t.Errorf("frames without their pixels keep the tracks %+v, want the fade alone", c.tracks[2])
	}

	// A library that shows no flip books is not asked to, and layers without one still go.
	calls = nil
	caps = uintptr(MotionCapsTracks | MotionCapsCommitNow)
	if s.SetMotionLayers([]graphicsdriver.MotionLayer{book}, graphicsdriver.MotionNow) {
		t.Error("SetMotionLayers() = true for a flip book with a library that shows none")
	}
	if len(calls) != 0 {
		t.Errorf("the native driver was called %d times with a flip book it does not show", len(calls))
	}
	if !s.SetMotionLayers(testMotionLayers(), graphicsdriver.MotionNow) || len(calls) != 1 {
		t.Errorf("layers without a flip book: %d calls, want 1", len(calls))
	}
}

func newBenchMotionSurface() *Surface {
	fnSet := purego.NewCallback(func(dev, surface, layers, count, layerSize, trackSize, flags uintptr) uintptr {
		return uintptr(StatusOK)
	})
	fnCaps := purego.NewCallback(func(dev, surface uintptr) uintptr {
		return uintptr(MotionCapsTracks | MotionCapsCommitNow | MotionCapsFrames | MotionCapsClipFade)
	})
	return &Surface{
		g:  &Graphics{lib: &library{fnSurfaceMotionCaps: fnCaps, fnSurfaceSetMotionLayers: fnSet}, dev: 1},
		id: 7,
	}
}

func BenchmarkSetMotionLayersEmpty(b *testing.B) {
	s := newBenchMotionSurface()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !s.SetMotionLayers(nil, graphicsdriver.MotionNow) {
			b.Fatal("SetMotionLayers = false")
		}
	}
}

func BenchmarkSetMotionLayersSprites(b *testing.B) {
	s := newBenchMotionSurface()
	sprite := image.NewRGBA(image.Rect(0, 0, 32, 32))
	ease := []graphicsdriver.MotionEase{
		{Kind: graphicsdriver.MotionBezier, X1: 0.42, Y1: 0, X2: 0.58, Y2: 1},
		{Kind: graphicsdriver.MotionStep},
	}
	begin := time.Now()
	layers := make([]graphicsdriver.MotionLayer, 8)
	for i := range layers {
		layers[i] = graphicsdriver.MotionLayer{
			ID:       uint64(i + 1),
			Frame:    image.Rect(i*40, 0, i*40+32, 32),
			Clip:     image.Rect(0, 0, 800, 600),
			ClipFade: graphicsdriver.MotionInsets{Top: 12, Bottom: 12},
			Scale:    2,
			AnchorX:  16,
			AnchorY:  16,
			Content: graphicsdriver.MotionContent{
				Kind:          graphicsdriver.MotionSprite,
				SpriteID:      uint64(100 + i),
				SpriteVersion: 1,
				Sprite:        sprite,
			},
			Tracks: []graphicsdriver.MotionTrack{
				{Property: graphicsdriver.MotionRotate, Values: []float32{0, 2 * math.Pi}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
				{Property: graphicsdriver.MotionOpacity, Values: []float32{1, 0.3, 1}, Times: []float32{0, 0.5, 1}, Eases: ease, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
			},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
			b.Fatal("SetMotionLayers = false")
		}
	}
}

func BenchmarkSetMotionLayersFlipbook(b *testing.B) {
	s := newBenchMotionSurface()
	frames := make([]*image.RGBA, 24)
	for i := range frames {
		frames[i] = image.NewRGBA(image.Rect(0, 0, 16, 16))
	}
	begin := time.Now()
	layers := make([]graphicsdriver.MotionLayer, 4)
	for i := range layers {
		layers[i] = graphicsdriver.MotionLayer{
			ID:       uint64(i + 1),
			Frame:    image.Rect(i*64, 0, i*64+64, 64),
			Clip:     image.Rect(0, 0, 800, 600),
			ClipFade: graphicsdriver.MotionInsets{Top: 8},
			Scale:    2,
			Content: graphicsdriver.MotionContent{
				Kind:          graphicsdriver.MotionFrames,
				SpriteID:      uint64(200 + i),
				SpriteVersion: 1,
				Frames:        frames,
			},
			Tracks: []graphicsdriver.MotionTrack{
				{Property: graphicsdriver.MotionFrame, Values: []float32{0, 24}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
				{Property: graphicsdriver.MotionTranslateX, Values: []float32{0, 40}, Eases: []graphicsdriver.MotionEase{{Kind: graphicsdriver.MotionBezier, X1: 0.4, X2: 0.6, Y2: 1}}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
			},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
			b.Fatal("SetMotionLayers = false")
		}
	}
}

func BenchmarkSetMotionLayersManyLayers(b *testing.B) {
	s := newBenchMotionSurface()
	sprite := image.NewRGBA(image.Rect(0, 0, 16, 16))
	frames := make([]*image.RGBA, 12)
	for i := range frames {
		frames[i] = image.NewRGBA(image.Rect(0, 0, 16, 16))
	}
	begin := time.Now()
	layers := make([]graphicsdriver.MotionLayer, 32)
	for i := range layers {
		l := graphicsdriver.MotionLayer{
			ID:    uint64(i + 1),
			Frame: image.Rect(i*20, 0, i*20+16, 16),
			Scale: 2,
			Tracks: []graphicsdriver.MotionTrack{
				{Property: graphicsdriver.MotionOpacity, Values: []float32{1, 0.5, 1}, Eases: []graphicsdriver.MotionEase{{Kind: graphicsdriver.MotionStep}, {Kind: graphicsdriver.MotionLinear}}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin},
			},
		}
		if i%4 == 0 {
			l.Content = graphicsdriver.MotionContent{Kind: graphicsdriver.MotionFrames, SpriteID: uint64(300 + i), SpriteVersion: 1, Frames: frames}
			l.Tracks = append(l.Tracks, graphicsdriver.MotionTrack{Property: graphicsdriver.MotionFrame, Values: []float32{0, 12}, Duration: time.Second, Repeat: math.Inf(1), Begin: begin})
		} else {
			l.Content = graphicsdriver.MotionContent{Kind: graphicsdriver.MotionSprite, SpriteID: uint64(300 + i), SpriteVersion: 1, Sprite: sprite}
		}
		layers[i] = l
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !s.SetMotionLayers(layers, graphicsdriver.MotionNow) {
			b.Fatal("SetMotionLayers = false")
		}
	}
}

// Verification for [zig_bridge_core-O5]: SetMotionLayers short-circuits before Pass 1 and
// scratch allocations when caps == 0, or when MotionNow / tracks lack required capabilities.
func TestSetMotionLayersCapsShortCircuit(t *testing.T) {
	var (
		nativeCaps uintptr
		setCalls   int
	)
	fnCaps := purego.NewCallback(func(dev, surface uintptr) uintptr { return nativeCaps })
	fnSet := purego.NewCallback(func(dev, surface, layers, count, layerSize, trackSize, flags uintptr) uintptr {
		setCalls++
		return uintptr(StatusOK)
	})
	s := &Surface{
		g:  &Graphics{lib: &library{fnSurfaceMotionCaps: fnCaps, fnSurfaceSetMotionLayers: fnSet}, dev: 1},
		id: 7,
	}

	// Build >16 trackless non-fade layers so Pass 1 would allocate sc.ids if not short-circuited.
	manyRects := make([]graphicsdriver.MotionLayer, 20)
	for i := range manyRects {
		manyRects[i] = graphicsdriver.MotionLayer{
			ID:      uint64(i + 1),
			Frame:   image.Rect(0, 0, 8, 8),
			Scale:   1,
			Content: graphicsdriver.MotionContent{Kind: graphicsdriver.MotionRect, Color: color.NRGBA{R: 255, A: 255}},
		}
	}

	// 1. caps == 0 short-circuits with 0 native calls and 0 scratch allocs.
	nativeCaps = 0
	if s.SetMotionLayers(manyRects, graphicsdriver.MotionWithFrame) {
		t.Fatal("SetMotionLayers with caps == 0 returned true, want false")
	}
	if setCalls != 0 {
		t.Fatalf("fnSet called %d times with caps == 0, want 0", setCalls)
	}
	if s.motionScratch.ids != nil || cap(s.motionScratch.layers) != 0 {
		t.Fatalf("motionScratch allocated despite caps == 0: ids=%v layersCap=%d", s.motionScratch.ids != nil, cap(s.motionScratch.layers))
	}

	// 2. MotionNow requires MotionCapsCommitNow.
	nativeCaps = uintptr(MotionCapsTracks)
	if s.SetMotionLayers(testMotionLayers(), graphicsdriver.MotionNow) || setCalls != 0 {
		t.Fatalf("MotionNow succeeded or called fnSet without MotionCapsCommitNow (setCalls=%d)", setCalls)
	}
	if !s.SetMotionLayers(testMotionLayers(), graphicsdriver.MotionWithFrame) || setCalls != 1 {
		t.Fatalf("MotionWithFrame with MotionCapsTracks failed (setCalls=%d)", setCalls)
	}

	// 3. Layers with tracks require MotionCapsTracks; trackless layers do not.
	setCalls = 0
	nativeCaps = uintptr(MotionCapsCommitNow)
	if s.SetMotionLayers(testMotionLayers(), graphicsdriver.MotionNow) || setCalls != 0 {
		t.Fatalf("tracked layers succeeded or called fnSet without MotionCapsTracks (setCalls=%d)", setCalls)
	}
	if !s.SetMotionLayers(manyRects[:2], graphicsdriver.MotionNow) || setCalls != 1 {
		t.Fatalf("trackless layers with MotionCapsCommitNow failed (setCalls=%d)", setCalls)
	}

	// 4. Native driver caps == 0 short-circuit allocates 0 bytes/op.
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	// Surface id 0 reports motion caps 0 on every native backend.
	unsupportedSurf := &Surface{g: g, id: 0}
	for range 4 {
		_ = unsupportedSurf.SetMotionLayers(manyRects, graphicsdriver.MotionWithFrame)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if unsupportedSurf.SetMotionLayers(manyRects, graphicsdriver.MotionWithFrame) {
			t.Fatal("unexpected true on unsupported surface")
		}
	}); !raceEnabled && allocs != 0 {
		t.Fatalf("native caps == 0 SetMotionLayers allocs/run = %.2f, want 0", allocs)
	}
}
