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

//go:build darwin && !ios

package metal

import (
	"errors"
	"hash/maphash"
	"image"
	"image/color"
	"math"
	"runtime"
	"slices"
	"structs"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/internal/cocoa"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// SupportsLoops reports whether s presents through the IOSurface swap chain
// where Core Animation sublayers can animate loops with zero GPU submissions.
// It reports false once s is disposed. It may be called from any goroutine.
func (s *Surface) SupportsLoops() bool {
	// view.chain is set once at initialize and never changes; whether it is still alive is
	// the chain's own state, read under its mutex.
	c := s.view.chain
	return c != nil && c.alive()
}

// SetLoops records the compositor-driven NativeLoops applied atomically in
// swapChain.present's Core Animation transaction. It may be called from any
// goroutine. The loops, including each Sprite's pixels, are copied: the caller
// may reuse or modify them as soon as SetLoops returns. A sprite with SpriteID 0
// is identified by its pixel content, so a reused buffer holding new pixels is
// shown anew. It reports false when s cannot present loops, or is disposed.
//
// Loops are motion layers (see graphicsdriver.MotionLayerFromLoop): SetLoops and SetMotionLayers
// replace what the other set.
func (s *Surface) SetLoops(loops []graphicsdriver.NativeLoop) bool {
	c := s.view.chain
	if c == nil {
		return false
	}
	now := time.Now()
	var layers []graphicsdriver.MotionLayer
	for i := range loops {
		if l, ok := graphicsdriver.MotionLayerFromLoop(&loops[i], now); ok {
			layers = append(layers, l)
		}
	}
	return c.setMotion(layers, graphicsdriver.MotionWithFrame, now)
}

var _ graphicsdriver.MotionSurface = (*Surface)(nil)

// MotionCaps implements graphicsdriver.MotionSurface. It may be called from any goroutine.
func (s *Surface) MotionCaps() graphicsdriver.MotionCaps {
	if !s.SupportsLoops() || loadCALoops() != nil {
		return graphicsdriver.MotionCaps{}
	}
	return graphicsdriver.MotionCaps{Tracks: true, CommitNow: true, Frames: true, ClipFade: true, ResidentSprites: true}
}

// HasMotionSprite implements graphicsdriver.MotionSurface. It reports whether s currently holds
// a GPU-resident sprite or flip book for (id, version) in its pending layers or GPU caches.
// It may be called from any goroutine.
func (s *Surface) HasMotionSprite(id, version uint64) bool {
	if id == 0 || version == 0 {
		return false
	}
	c := s.view.chain
	if c == nil {
		return false
	}
	return c.hasMotionSprite(id, version)
}

// SetMotionLayers implements graphicsdriver.MotionSurface: the layers are Core Animation
// sublayers of the swap chain's layer, and their tracks its animations, which the window server
// runs. It may be called from any goroutine.
func (s *Surface) SetMotionLayers(layers []graphicsdriver.MotionLayer, commit graphicsdriver.MotionCommit) bool {
	c := s.view.chain
	if c == nil || !graphicsdriver.ValidMotionLayers(layers) {
		return false
	}
	for i := range layers {
		if layers[i].Content.Kind == graphicsdriver.MotionImage {
			return false
		}
	}
	return c.setMotion(layers, commit, time.Now())
}

type cgPoint struct {
	_    structs.HostLayout
	X, Y float64
}

type cgRect struct {
	_      structs.HostLayout
	Origin cgPoint
	Size   cocoa.CGSize
}

var (
	caLoopOnce sync.Once
	caLoopErr  error

	class_CAKeyframeAnimation   objc.Class
	class_CAMediaTimingFunction objc.Class
	class_NSNumber              objc.Class
	class_CAGradientLayer       objc.Class
	class_NSValue               objc.Class
	class_NSArray               objc.Class

	sel_addSublayer               = objc.RegisterName("addSublayer:")
	sel_removeFromSuperlayer      = objc.RegisterName("removeFromSuperlayer")
	sel_bounds                    = objc.RegisterName("bounds")
	sel_setFrame                  = objc.RegisterName("setFrame:")
	sel_setBounds                 = objc.RegisterName("setBounds:")
	sel_setPosition               = objc.RegisterName("setPosition:")
	sel_setAnchorPoint            = objc.RegisterName("setAnchorPoint:")
	sel_setZPosition              = objc.RegisterName("setZPosition:")
	sel_setOpacity                = objc.RegisterName("setOpacity:")
	sel_setValueForKeyPath        = objc.RegisterName("setValue:forKeyPath:")
	sel_setGeometryFlipped        = objc.RegisterName("setGeometryFlipped:")
	sel_setMask                   = objc.RegisterName("setMask:")
	sel_setColors                 = objc.RegisterName("setColors:")
	sel_setLocations              = objc.RegisterName("setLocations:")
	sel_setStartPoint             = objc.RegisterName("setStartPoint:")
	sel_setEndPoint               = objc.RegisterName("setEndPoint:")
	sel_setMasksToBounds          = objc.RegisterName("setMasksToBounds:")
	sel_setAllowsGroupOpacity     = objc.RegisterName("setAllowsGroupOpacity:")
	sel_setCornerRadius           = objc.RegisterName("setCornerRadius:")
	sel_setContentsScale          = objc.RegisterName("setContentsScale:")
	sel_setBackgroundColor        = objc.RegisterName("setBackgroundColor:")
	sel_addAnimationForKey        = objc.RegisterName("addAnimation:forKey:")
	sel_removeAnimationForKey     = objc.RegisterName("removeAnimationForKey:")
	sel_removeAllAnimations       = objc.RegisterName("removeAllAnimations")
	sel_animationWithKeyPath      = objc.RegisterName("animationWithKeyPath:")
	sel_setValues                 = objc.RegisterName("setValues:")
	sel_setKeyTimes               = objc.RegisterName("setKeyTimes:")
	sel_setCalculationMode        = objc.RegisterName("setCalculationMode:")
	sel_setContentsRect           = objc.RegisterName("setContentsRect:")
	sel_valueWithRect             = objc.RegisterName("valueWithRect:")
	sel_setTimingFunctions        = objc.RegisterName("setTimingFunctions:")
	sel_setDuration               = objc.RegisterName("setDuration:")
	sel_setBeginTime              = objc.RegisterName("setBeginTime:")
	sel_setRepeatCount            = objc.RegisterName("setRepeatCount:")
	sel_setAutoreverses           = objc.RegisterName("setAutoreverses:")
	sel_setFillMode               = objc.RegisterName("setFillMode:")
	sel_setRemovedOnCompletion    = objc.RegisterName("setRemovedOnCompletion:")
	sel_functionWithName          = objc.RegisterName("functionWithName:")
	sel_functionWithControlPoints = objc.RegisterName("functionWithControlPoints::::")
	sel_numberWithDouble          = objc.RegisterName("numberWithDouble:")
	sel_arrayWithObjectsCount     = objc.RegisterName("arrayWithObjects:count:")

	caCurrentMediaTime       func() float64
	cgColorCreate            func(cs uintptr, components *float64) uintptr
	cgColorRelease           func(c uintptr)
	cgColorSpaceCreateByName func(name uintptr) uintptr
	cgColorSpaceDeviceRGB    func() uintptr
	cgColorSpaceRelease      func(cs uintptr)

	// Cached NSStrings (retained for process lifetime): the key path a property is animated
	// and set by, and the key its animation is kept under.
	nsMotionKeyPaths [graphicsdriver.MotionPropertyCount]objc.ID
	nsMotionAnimKeys [graphicsdriver.MotionPropertyCount]objc.ID
	nsTimingLinear   objc.ID
	nsFillModeBoth   objc.ID
	// nsCalculationDiscrete is kCAAnimationDiscrete: each value until the next one's time.
	nsCalculationDiscrete objc.ID
	nsFillModeRemoved     objc.ID
	sharedRGBSpace        uintptr
	timingFuncLinear      objc.ID
	motionKeyPathNames    = [graphicsdriver.MotionPropertyCount]string{
		graphicsdriver.MotionOpacity:    "opacity",
		graphicsdriver.MotionTranslateX: "transform.translation.x",
		graphicsdriver.MotionTranslateY: "transform.translation.y",
		graphicsdriver.MotionScale:      "transform.scale",
		graphicsdriver.MotionScaleX:     "transform.scale.x",
		graphicsdriver.MotionScaleY:     "transform.scale.y",
		graphicsdriver.MotionRotate:     "transform.rotation.z",
		graphicsdriver.MotionFrame:      "contentsRect",
	}
)

func loadCALoops() error {
	caLoopOnce.Do(func() {
		qc, err := purego.Dlopen("/System/Library/Frameworks/QuartzCore.framework/QuartzCore", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			caLoopErr = err
			return
		}
		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			caLoopErr = err
			return
		}
		class_CAKeyframeAnimation = objc.GetClass("CAKeyframeAnimation")
		class_CAMediaTimingFunction = objc.GetClass("CAMediaTimingFunction")
		class_CAGradientLayer = objc.GetClass("CAGradientLayer")
		class_NSNumber = objc.GetClass("NSNumber")
		class_NSValue = objc.GetClass("NSValue")
		class_NSArray = objc.GetClass("NSArray")
		if class_CAGradientLayer == 0 || class_CAKeyframeAnimation == 0 || class_CAMediaTimingFunction == 0 || class_NSNumber == 0 || class_NSValue == 0 || class_NSArray == 0 {
			caLoopErr = errors.New("metal: Core Animation classes unavailable")
			return
		}

		purego.RegisterLibFunc(&caCurrentMediaTime, qc, "CACurrentMediaTime")
		purego.RegisterLibFunc(&cgColorCreate, cg, "CGColorCreate")
		purego.RegisterLibFunc(&cgColorRelease, cg, "CGColorRelease")
		purego.RegisterLibFunc(&cgColorSpaceCreateByName, cg, "CGColorSpaceCreateWithName")
		purego.RegisterLibFunc(&cgColorSpaceDeviceRGB, cg, "CGColorSpaceCreateDeviceRGB")
		purego.RegisterLibFunc(&cgColorSpaceRelease, cg, "CGColorSpaceRelease")

		for p, name := range motionKeyPathNames {
			nsMotionKeyPaths[p] = cocoa.NSString_alloc().InitWithUTF8String(name).ID
			nsMotionAnimKeys[p] = cocoa.NSString_alloc().InitWithUTF8String("ggfx.motion." + name).ID
		}
		nsTimingLinear = cocoa.NSString_alloc().InitWithUTF8String("linear").ID
		nsFillModeBoth = cocoa.NSString_alloc().InitWithUTF8String("both").ID
		nsCalculationDiscrete = cocoa.NSString_alloc().InitWithUTF8String("discrete").ID
		nsFillModeRemoved = cocoa.NSString_alloc().InitWithUTF8String("removed").ID
		timingFuncLinear = objc.ID(class_CAMediaTimingFunction).Send(sel_functionWithName, nsTimingLinear)
		timingFuncLinear.Send(sel_retain)
		sharedRGBSpace = cgColorSpaceDeviceRGB()
	})
	return caLoopErr
}

// motionBeginTolerance is how far apart two starts of the same track may be for the one running
// to go on (see graphicsdriver.MotionTrack.Begin).
const motionBeginTolerance = 0.004

// motionTrack is a graphicsdriver.MotionTrack as the manager keeps it: its times and easings
// written out, and its start on the host's clock (CACurrentMediaTime), fixed when it was set.
type motionTrack struct {
	prop      graphicsdriver.MotionProperty
	values    []float32
	times     []float32
	eases     []graphicsdriver.MotionEase
	duration  float64
	repeat    float64
	alternate bool
	hold      bool
	keepPhase bool
	begin     float64
}

func (t *motionTrack) constant() bool {
	return len(t.values) == 1
}

// sameShape reports whether t and o are the same motion, whenever each starts.
func (t *motionTrack) sameShape(o *motionTrack) bool {
	if t.prop != o.prop || len(t.values) != len(o.values) {
		return false
	}
	for i, v := range t.values {
		if v != o.values[i] {
			return false
		}
	}
	if t.constant() {
		return true
	}
	if t.duration != o.duration || t.repeat != o.repeat || t.alternate != o.alternate || t.hold != o.hold || t.keepPhase != o.keepPhase {
		return false
	}
	for i, v := range t.times {
		if v != o.times[i] {
			return false
		}
	}
	for i, e := range t.eases {
		if e != o.eases[i] {
			return false
		}
	}
	return true
}

func newMotionTrack(src *graphicsdriver.MotionTrack, hostNow float64, now time.Time) motionTrack {
	n := len(src.Values)
	t := motionTrack{prop: src.Property, values: append([]float32(nil), src.Values...)}
	if n == 1 {
		return t
	}
	t.times = make([]float32, n)
	if src.Times != nil {
		copy(t.times, src.Times)
	} else {
		for i := range t.times {
			t.times[i] = float32(i) / float32(n-1)
		}
	}
	t.eases = make([]graphicsdriver.MotionEase, n-1)
	for i := range t.eases {
		if src.Eases != nil {
			t.eases[i] = src.Eases[i]
		}
		if t.eases[i].Kind != graphicsdriver.MotionBezier {
			t.eases[i] = graphicsdriver.MotionEase{Kind: t.eases[i].Kind}
		}
	}
	t.duration = src.Duration.Seconds()
	t.repeat = src.Repeat
	if t.repeat == 0 {
		t.repeat = 1
	}
	t.alternate = src.Alternate
	t.hold = src.Hold
	t.keepPhase = src.KeepsPhase()
	t.begin = hostNow
	if !src.Begin.IsZero() {
		t.begin = hostNow - now.Sub(src.Begin).Seconds()
	}
	return t
}

type motionSpriteKey struct {
	spriteID, version uint64
	w, h              int
	col               color.NRGBA
	// frames is how many frames the image holds, for a flip book's: w and h are then a
	// frame's.
	frames int
}

type motionContentKey struct {
	kind   graphicsdriver.MotionContentKind
	sprite motionSpriteKey
	// spriteSum is the sprite's content hash, set only when SpriteID == 0: an unkeyed sprite is
	// identified by its pixels, so new pixels in a reused buffer refresh the layer and the same
	// pixels in a new buffer do not.
	spriteSum    uint64
	col          color.NRGBA
	cornerRadius float64
	// book is a flip book's image, which the layer that shows it holds: a book made again under
	// its name is another image.
	book uintptr
}

// motionLayer is a MotionLayer as SetMotionLayers saw it. sprite points at a copy the
// motionManager owns, since the caller may reuse its image as soon as the call returns while the
// copy is read later, at the next present, on the rendering or the main thread.
type motionLayer struct {
	id, parent       uint64
	frame, clip      image.Rectangle
	clipRadius       float32
	clipFade         graphicsdriver.MotionInsets
	scale            float64
	anchorX, anchorY float32
	kind             graphicsdriver.MotionContentKind
	col              color.NRGBA
	cornerRadius     float32
	spriteID         uint64
	spriteVersion    uint64
	sprite           *image.RGBA
	spriteW, spriteH int
	// surface is a retained IOSurfaceRef for a GPU-resident MotionSprite resolved from
	// spriteCache without CPU pixels (sprite == nil).
	surface uintptr
	// spriteSum is the content hash of an unkeyed sprite's pixels.
	spriteSum uint64
	// book is a flip book: the one image of its frames, multiplied by the layer's color, as the
	// IOSurface its layer shows. The layer holds a reference, and nothing else is kept of the
	// frames. grid is how they lie in it.
	book   uintptr
	grid   graphicsdriver.MotionFrameGrid
	tracks []motionTrack
}

func (l *motionLayer) hasKeyedSprite() bool {
	if l.spriteID == 0 || l.spriteVersion == 0 {
		return false
	}
	switch l.kind {
	case graphicsdriver.MotionSprite:
		return l.sprite != nil || l.surface != 0
	case graphicsdriver.MotionFrames:
		return l.book != 0
	default:
		return false
	}
}

// motionTint returns the color that a sprite or a flip book of color c is multiplied by: none is
// white.
func motionTint(c color.NRGBA) color.NRGBA {
	if c == (color.NRGBA{}) {
		return color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	}
	return c
}

// releaseMotionSurfaces gives up the IOSurface references that layers hold (flip books and
// GPU-resident sprites).
func releaseMotionSurfaces(layers []motionLayer) {
	for i := range layers {
		l := &layers[i]
		if l.book != 0 {
			purego.SyscallN(ioSurface.cfRelease, l.book)
			l.book = 0
		}
		if l.surface != 0 {
			purego.SyscallN(ioSurface.cfRelease, l.surface)
			l.surface = 0
		}
	}
}

// spriteHasPixels reports whether sp has the pixels its bounds say it has.
func spriteHasPixels(sp *image.RGBA) bool {
	if sp == nil {
		return false
	}
	b := sp.Bounds()
	if b.Empty() || sp.Stride < 4*b.Dx() {
		return false
	}
	first := sp.PixOffset(b.Min.X, b.Min.Y)
	return first >= 0 && len(sp.Pix)-first >= (b.Dy()-1)*sp.Stride+4*b.Dx()
}

// loopSpriteSeed seeds the content hash of unkeyed sprites.
var loopSpriteSeed = maphash.MakeSeed()

// loopSpriteSum returns the content hash of src's pixels within its bounds.
func loopSpriteSum(src *image.RGBA) uint64 {
	b := src.Bounds()
	var h maphash.Hash
	h.SetSeed(loopSpriteSeed)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		i := src.PixOffset(b.Min.X, y)
		h.Write(src.Pix[i : i+4*b.Dx()])
	}
	return h.Sum64()
}

// cloneLoopSprite returns a copy of src's pixels within its bounds.
func cloneLoopSprite(src *image.RGBA) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		copy(dst.Pix[dst.PixOffset(b.Min.X, y):], src.Pix[src.PixOffset(b.Min.X, y):src.PixOffset(b.Max.X, y)])
	}
	return dst
}

// motionResidencyKey identifies a keyed sprite or flip book in O(1) residency queries.
type motionResidencyKey struct {
	id, version uint64
}

// motionSpriteEntry is a cached IOSurfaceRef and when it was last used, for LRU eviction.
type motionSpriteEntry struct {
	surface uintptr
	bytes   uint64
	used    uint64
}

// motionBookEntry is a cached flip-book atlas IOSurfaceRef, its grid, and LRU metadata.
type motionBookEntry struct {
	surface uintptr
	grid    graphicsdriver.MotionFrameGrid
	bytes   uint64
	used    uint64
}

const (
	trackAtRest = iota
	trackConstant
	trackAnimated
)

// appliedTrack is what a slot's content layer has for one property: nothing, a value set on the
// layer, or an animation.
type appliedTrack struct {
	state uint8
	// value is the constant, in the layer's units.
	value float64
	// track is the animation's track, and unit the points per pixel its values were scaled by.
	track motionTrack
	unit  float64
	// grid is the grid the frames of MotionFrame were taken from.
	grid graphicsdriver.MotionFrameGrid
}

// motionSlot holds the retained Core Animation clip + content CALayer pair of one layer: the
// clip layer stays put and masks, the content layer in it shows and moves, and holds the clip
// layers of the layers in this one.
type motionSlot struct {
	id           uint64
	clipLayer    objc.ID
	fade         motionFade
	contentLayer objc.ID
	// attached reports that clipLayer is in a layer: parent's content layer, or with no parent
	// the root.
	attached      bool
	parent        *motionSlot
	geomSet       bool
	zPosition     float64
	hasClip       bool
	clipFrame     cgRect
	clipRadius    float64
	contentBounds cgRect
	anchor        cgPoint
	position      cgPoint
	contentsScale float64
	content       motionContentKey
	hasContent    bool
	tracks        [graphicsdriver.MotionPropertyCount]appliedTrack
}

func (s *motionSlot) destroy() {
	if s.contentLayer != 0 {
		cocoa.MsgSend0(s.contentLayer, sel_removeAllAnimations)
		cocoa.MsgSend0(s.contentLayer, sel_removeFromSuperlayer)
		cocoa.MsgSend0(s.contentLayer, sel_release)
		s.contentLayer = 0
	}
	if s.clipLayer != 0 {
		cocoa.MsgSend0(s.clipLayer, sel_removeFromSuperlayer)
		cocoa.MsgSend0(s.clipLayer, sel_release)
		s.clipLayer = 0
	}
	s.attached, s.parent = false, nil
}

// motionManager owns the flipped container sublayer, the layers' sublayers, and
// cached IOSurface sprites for a swapChain. All methods are called with
// swapChain.mu held.
type motionManager struct {
	root          objc.ID
	rootBoundsSet bool
	rootBounds    cgRect
	pending       []motionLayer
	// dirty reports that pending differs from what the layers show, so the next applyLocked
	// rebuilds them.
	dirty       bool
	lastPxW     int
	lastPxH     int
	cgSpace     uintptr // CGColorSpaceRef matching swapChain.colorSpace
	cgSpaceName uintptr
	slots       []*motionSlot
	// spriteCache holds the IOSurfaces of keyed sprites (SpriteID != 0), retained until evicted
	// least recently used first or cleared; spriteClock orders their uses.
	spriteCache      map[motionSpriteKey]motionSpriteEntry
	spriteCacheBytes uint64
	// bookCache holds the IOSurface atlases of keyed flip books (SpriteID != 0), bounded by
	// count and byte budget and evicted least recently used first.
	bookCache      map[motionSpriteKey]motionBookEntry
	bookCacheBytes uint64
	// resident counts live references to keyed (SpriteID, SpriteVersion) pairs (both non-zero)
	// across pending, spriteCache, and bookCache for O(1) HasMotionSprite lookups.
	resident    map[motionResidencyKey]uint32
	spriteClock uint64

	// What the manager did so far, for tests.
	slotsMade, contentsSet, animationsSet, constantsSet, spritesCopied, spritesHashed, spritesBuilt int
	rootFramesSet, geomPropsSet                                                                     int
}

func (m *motionManager) addResident(id, version uint64) {
	if id == 0 || version == 0 {
		return
	}
	if m.resident == nil {
		m.resident = make(map[motionResidencyKey]uint32, 16)
	}
	m.resident[motionResidencyKey{id: id, version: version}]++
}

func (m *motionManager) removeResident(id, version uint64) {
	if id == 0 || version == 0 {
		return
	}
	k := motionResidencyKey{id: id, version: version}
	if n := m.resident[k]; n <= 1 {
		delete(m.resident, k)
	} else {
		m.resident[k] = n - 1
	}
}

func (m *motionManager) hasSprite(id, version uint64) bool {
	if id == 0 || version == 0 {
		return false
	}
	return m.resident[motionResidencyKey{id: id, version: version}] > 0
}

func (m *motionManager) releasePendingLayers(layers []motionLayer) {
	for i := range layers {
		l := &layers[i]
		if l.hasKeyedSprite() {
			m.removeResident(l.spriteID, l.spriteVersion)
		}
		if l.book != 0 {
			purego.SyscallN(ioSurface.cfRelease, l.book)
			l.book = 0
		}
		if l.surface != 0 {
			purego.SyscallN(ioSurface.cfRelease, l.surface)
			l.surface = 0
		}
	}
}

// setPending records layers for the next applyLocked. hostNow and now are the same moment on the
// host's clock and Go's. It copies each sprite's pixels, reusing the copy already pending for a
// sprite of the same name or the same pixels, so the caller may reuse its images at once. A track
// that a pending layer of the same ID already runs goes on from where it is. It reports false,
// changing nothing, when a resident-sprite reference cannot be resolved or a frame track exceeds
// MaxMotionKeys.
func (m *motionManager) setPending(layers []graphicsdriver.MotionLayer, hostNow float64, now time.Time) bool {
	if len(layers) == 0 {
		if len(m.pending) > 0 || len(m.slots) > 0 {
			m.releasePendingLayers(m.pending)
			clear(m.pending)
			m.pending = m.pending[:0]
			m.dirty = true
		}
		return true
	}
	prev := m.pending
	prevByID := make(map[uint64]*motionLayer, len(prev))
	for i := range prev {
		if prev[i].id != 0 {
			if _, dup := prevByID[prev[i].id]; !dup {
				prevByID[prev[i].id] = &prev[i]
			}
		}
	}
	next := make([]motionLayer, len(layers))
	for i := range layers {
		src := &layers[i]
		l := &next[i]
		*l = motionLayer{
			id: src.ID, parent: src.Parent,
			frame: src.Frame, clip: src.Clip, clipRadius: src.ClipRadius, clipFade: src.ClipFade,
			scale:   src.Scale,
			anchorX: src.AnchorX, anchorY: src.AnchorY,
			kind: src.Content.Kind, col: src.Content.Color, cornerRadius: src.Content.CornerRadius,
		}
		switch l.kind {
		case graphicsdriver.MotionSprite:
			l.spriteID, l.spriteVersion = src.Content.SpriteID, src.Content.SpriteVersion
			if src.Content.Sprite == nil {
				if !m.ownResidentSprite(l, prev, next[:i]) {
					releaseMotionSurfaces(next[:i+1])
					return false
				}
			} else if !spriteHasPixels(src.Content.Sprite) {
				// A sprite with no pixels, or fewer than its bounds say, shows nothing.
				l.kind = graphicsdriver.MotionNone
			} else {
				m.ownSprite(l, src.Content.Sprite, prev, next[:i])
			}
		case graphicsdriver.MotionFrames:
			l.spriteID, l.spriteVersion = src.Content.SpriteID, src.Content.SpriteVersion
			if len(src.Content.Frames) == 0 {
				if !m.ownResidentFrames(l, prev, next[:i]) {
					releaseMotionSurfaces(next[:i+1])
					return false
				}
			} else if !m.ownFrames(l, src.Content.Frames, prev, next[:i]) {
				// As a sprite does, frames without their pixels show nothing.
				l.kind = graphicsdriver.MotionNone
			}
		}

		var old *motionLayer
		if l.id != 0 {
			old = prevByID[l.id]
		} else if i < len(prev) && prev[i].id == 0 {
			old = &prev[i]
		}
		l.tracks = make([]motionTrack, 0, len(src.Tracks))
		for j := range src.Tracks {
			st := &src.Tracks[j]
			if st.Property == graphicsdriver.MotionFrame {
				if l.kind != graphicsdriver.MotionFrames {
					continue
				}
				// The frames a pass shows, and when, are the track the layer runs.
				values, times, ok := graphicsdriver.MotionFrameKeys(st, l.grid.Count)
				if !ok {
					releaseMotionSurfaces(next[:i+1])
					return false
				}
				frames := *st
				frames.Values, frames.Times, frames.Eases = values, times, nil
				st = &frames
			}
			t := newMotionTrack(st, hostNow, now)
			if old != nil && !t.constant() {
				for k := range old.tracks {
					o := &old.tracks[k]
					if o.prop == t.prop && !o.constant() && t.sameShape(o) && (t.keepPhase || math.Abs(t.begin-o.begin) <= motionBeginTolerance) {
						t.begin = o.begin
						break
					}
				}
			}
			l.tracks = append(l.tracks, t)
		}
	}
	// Commit atomically: register new residency & cache entries before releasing prev.
	for i := range next {
		l := &next[i]
		if l.hasKeyedSprite() {
			m.addResident(l.spriteID, l.spriteVersion)
		}
		if l.kind == graphicsdriver.MotionFrames && l.spriteID != 0 && l.book != 0 {
			key := motionSpriteKey{spriteID: l.spriteID, version: l.spriteVersion, w: l.grid.W, h: l.grid.H, col: motionTint(l.col), frames: l.grid.Count}
			m.cacheBookSurfaceLocked(key, l.grid, l.book)
		} else if l.kind == graphicsdriver.MotionSprite && l.spriteID != 0 && l.surface != 0 {
			key := motionSpriteKey{spriteID: l.spriteID, version: l.spriteVersion, w: l.spriteW, h: l.spriteH, col: motionTint(l.col)}
			m.touchSpriteCacheLocked(key)
		}
	}
	m.pending = next
	m.dirty = true
	// What next shows of them it holds itself.
	m.releasePendingLayers(prev)
	return true
}

// ownResidentSprite resolves a keyed MotionSprite with Sprite == nil against spriteCache (which
// lets ggfx drop its own CPU copy too) or an already-pending layer.
func (m *motionManager) ownResidentSprite(l *motionLayer, prev, next []motionLayer) bool {
	if l.spriteID == 0 || l.spriteVersion == 0 {
		return false
	}
	tint := motionTint(l.col)
	var (
		bestKey   motionSpriteKey
		bestEntry motionSpriteEntry
		found     bool
	)
	for k, e := range m.spriteCache {
		if k.spriteID == l.spriteID && k.version == l.spriteVersion && k.frames == 0 && k.col == tint && e.surface != 0 {
			if !found || e.used > bestEntry.used {
				bestKey, bestEntry, found = k, e, true
			}
		}
	}
	if found {
		purego.SyscallN(ioSurface.cfRetain, bestEntry.surface)
		l.surface = bestEntry.surface
		l.spriteW, l.spriteH = bestKey.w, bestKey.h
		return true
	}
	for _, list := range [2][]motionLayer{next, prev} {
		for i := range list {
			o := &list[i]
			if o.kind != graphicsdriver.MotionSprite || o.spriteID != l.spriteID || o.spriteVersion != l.spriteVersion {
				continue
			}
			if o.sprite != nil {
				l.sprite = o.sprite
				l.spriteW, l.spriteH = o.spriteW, o.spriteH
				return true
			}
			if o.surface != 0 && motionTint(o.col) == tint {
				purego.SyscallN(ioSurface.cfRetain, o.surface)
				l.surface = o.surface
				l.spriteW, l.spriteH = o.spriteW, o.spriteH
				return true
			}
		}
	}
	return false
}

// ownSprite gives l a copy of sp that the manager owns: the one a layer of prev or of next
// already holds for a sprite of the same name, or of the same pixels when it has no name.
func (m *motionManager) ownSprite(l *motionLayer, sp *image.RGBA, prev, next []motionLayer) {
	size := sp.Bounds().Size()
	l.spriteW, l.spriteH = size.X, size.Y
	if l.spriteID == 0 {
		l.spriteSum = loopSpriteSum(sp)
		m.spritesHashed++
	}
	tint := motionTint(l.col)
	for _, list := range [2][]motionLayer{next, prev} {
		for i := range list {
			o := &list[i]
			if o.kind != graphicsdriver.MotionSprite || o.spriteID != l.spriteID || o.spriteW != size.X || o.spriteH != size.Y {
				continue
			}
			if (l.spriteID != 0 && o.spriteVersion == l.spriteVersion) || (l.spriteID == 0 && o.spriteSum == l.spriteSum) {
				if o.sprite != nil {
					l.sprite = o.sprite
					return
				}
				if o.surface != 0 && motionTint(o.col) == tint {
					purego.SyscallN(ioSurface.cfRetain, o.surface)
					l.surface = o.surface
					return
				}
			}
		}
	}
	l.sprite = cloneLoopSprite(sp)
	m.spritesCopied++
}

// ownResidentFrames resolves a keyed MotionFrames with len(Frames) == 0 against pending layers
// or bookCache.
func (m *motionManager) ownResidentFrames(l *motionLayer, prev, next []motionLayer) bool {
	if l.spriteID == 0 || l.spriteVersion == 0 {
		return false
	}
	tint := motionTint(l.col)
	for _, list := range [2][]motionLayer{next, prev} {
		for i := range list {
			o := &list[i]
			if o.kind != graphicsdriver.MotionFrames || o.book == 0 || o.spriteID != l.spriteID || o.spriteVersion != l.spriteVersion || motionTint(o.col) != tint {
				continue
			}
			purego.SyscallN(ioSurface.cfRetain, o.book)
			l.book = o.book
			l.grid = o.grid
			return true
		}
	}
	var (
		best  motionBookEntry
		found bool
	)
	for k, e := range m.bookCache {
		if k.spriteID == l.spriteID && k.version == l.spriteVersion && k.frames > 0 && k.col == tint && e.surface != 0 {
			if !found || e.used > best.used {
				best, found = e, true
			}
		}
	}
	if found {
		purego.SyscallN(ioSurface.cfRetain, best.surface)
		l.book = best.surface
		l.grid = best.grid
		return true
	}
	return false
}

// ownFrames gives l the flip book of frames and its grid: the one a layer of prev, of next, or
// bookCache already holds for frames of the same name, or of the same pixels when they have no
// name, in the same color. A book is the one image of its frames as an IOSurface, which is all
// that is kept of them: a layer shows it as it is. It reports false for frames that have not the
// pixels their bounds say, and when no image can be made.
func (m *motionManager) ownFrames(l *motionLayer, frames []*image.RGBA, prev, next []motionLayer) bool {
	for _, f := range frames {
		if !spriteHasPixels(f) {
			return false
		}
	}
	size := frames[0].Bounds().Size()
	grid, ok := graphicsdriver.MotionFramesGrid(size.X, size.Y, len(frames))
	if !ok {
		return false
	}
	l.grid = grid
	if l.spriteID == 0 {
		var h maphash.Hash
		h.SetSeed(loopSpriteSeed)
		for _, f := range frames {
			for y := range size.Y {
				h.Write(f.Pix[y*f.Stride : y*f.Stride+4*size.X])
			}
		}
		l.spriteSum = h.Sum64()
		m.spritesHashed++
	}
	tint := motionTint(l.col)
	for _, list := range [2][]motionLayer{next, prev} {
		for i := range list {
			o := &list[i]
			if o.book == 0 || o.spriteID != l.spriteID || o.grid != grid || motionTint(o.col) != tint {
				continue
			}
			if (l.spriteID != 0 && o.spriteVersion == l.spriteVersion) || (l.spriteID == 0 && o.spriteSum == l.spriteSum) {
				purego.SyscallN(ioSurface.cfRetain, o.book)
				l.book = o.book
				return true
			}
		}
	}
	if l.spriteID != 0 {
		key := motionSpriteKey{spriteID: l.spriteID, version: l.spriteVersion, w: grid.W, h: grid.H, col: tint, frames: grid.Count}
		if e, ok := m.bookCache[key]; ok && e.surface != 0 {
			purego.SyscallN(ioSurface.cfRetain, e.surface)
			l.book = e.surface
			return true
		}
	}
	// Pack and tint frames directly into the locked IOSurface without allocating a temporary
	// heap atlas. The color space is set to the swap chain's when the book is shown.
	l.book = newTintedFramesSurface(frames, grid, tint, 0)
	if l.book == 0 {
		return false
	}
	m.spritesCopied++
	m.spritesBuilt++
	return true
}

// clearLocked forgets the pending layers and tears down every layer and cached sprite, for a swap
// chain released for good.
func (m *motionManager) clearLocked() {
	m.releasePendingLayers(m.pending)
	clear(m.pending)
	m.pending = m.pending[:0]
	m.dirty = false
	m.destroyLayersLocked()
	clear(m.resident)
}

// dropLayersLocked tears down every layer and cached sprite, for a swap chain whose window is no
// longer shown, but keeps the pending layers and marks them dirty: the first present after the
// window returns applies them again, as nobody sets again layers that did not change. Their
// tracks go on from where they would be then, as their starts are kept.
func (m *motionManager) dropLayersLocked() {
	m.destroyLayersLocked()
	m.dirty = len(m.pending) > 0
}

// destroyLayersLocked removes and releases the root layer, the slots' layers, the cached sprites
// and books, and the color space. Callers run it inside a CATransaction with actions disabled.
func (m *motionManager) destroyLayersLocked() {
	m.lastPxW, m.lastPxH = 0, 0
	if len(m.slots) == 0 && m.root == 0 && len(m.spriteCache) == 0 && len(m.bookCache) == 0 && m.cgSpace == 0 {
		return
	}
	// An autorelease pool is its thread's: the goroutine stays on this one until it is released.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	for _, s := range m.slots {
		s.destroy()
	}
	clear(m.slots)
	m.slots = m.slots[:0]
	if m.root != 0 {
		cocoa.MsgSend0(m.root, sel_removeFromSuperlayer)
		cocoa.MsgSend0(m.root, sel_release)
		m.root = 0
	}
	m.rootBoundsSet = false
	m.rootBounds = cgRect{}
	for k, e := range m.spriteCache {
		if e.surface != 0 {
			purego.SyscallN(ioSurface.cfRelease, e.surface)
		}
		m.removeResident(k.spriteID, k.version)
		delete(m.spriteCache, k)
	}
	m.spriteCacheBytes = 0
	for k, e := range m.bookCache {
		if e.surface != 0 {
			purego.SyscallN(ioSurface.cfRelease, e.surface)
		}
		m.removeResident(k.spriteID, k.version)
		delete(m.bookCache, k)
	}
	m.bookCacheBytes = 0
	if m.cgSpace != 0 {
		cgColorSpaceRelease(m.cgSpace)
		m.cgSpace = 0
		m.cgSpaceName = 0
	}
}

func (m *motionManager) colorSpaceLocked(name uintptr) uintptr {
	if name != 0 {
		if m.cgSpace != 0 && m.cgSpaceName == name {
			return m.cgSpace
		}
		if m.cgSpace != 0 {
			cgColorSpaceRelease(m.cgSpace)
			m.cgSpace = 0
			m.cgSpaceName = 0
		}
		if cs := cgColorSpaceCreateByName(name); cs != 0 {
			m.cgSpace = cs
			m.cgSpaceName = name
			return cs
		}
	}
	return sharedRGBSpace
}

const (
	maxCachedLoopSprites     = 32
	maxCachedSpriteBytes     = 32 << 20
	maxCachedMotionBooks     = 32
	maxCachedMotionBookBytes = 64 << 20
)

func (m *motionManager) touchSpriteCacheLocked(key motionSpriteKey) {
	if e, ok := m.spriteCache[key]; ok {
		m.spriteClock++
		e.used = m.spriteClock
		m.spriteCache[key] = e
	}
}

func (m *motionManager) cacheSpriteSurfaceLocked(key motionSpriteKey, surface uintptr) {
	if key.spriteID == 0 || surface == 0 {
		return
	}
	if m.spriteCache == nil {
		m.spriteCache = make(map[motionSpriteKey]motionSpriteEntry, 8)
	}
	if e, ok := m.spriteCache[key]; ok {
		m.spriteClock++
		e.used = m.spriteClock
		m.spriteCache[key] = e
		return
	}
	bytes := uint64(key.w) * uint64(key.h) * 4
	if bytes > maxCachedSpriteBytes {
		return
	}
	for len(m.spriteCache) >= maxCachedLoopSprites || (len(m.spriteCache) > 0 && m.spriteCacheBytes+bytes > maxCachedSpriteBytes) {
		m.evictLRUSpriteLocked()
	}
	purego.SyscallN(ioSurface.cfRetain, surface)
	m.spriteClock++
	m.spriteCache[key] = motionSpriteEntry{surface: surface, bytes: bytes, used: m.spriteClock}
	m.spriteCacheBytes += bytes
	m.addResident(key.spriteID, key.version)
}

func (m *motionManager) cacheBookSurfaceLocked(key motionSpriteKey, grid graphicsdriver.MotionFrameGrid, surface uintptr) {
	if key.spriteID == 0 || surface == 0 {
		return
	}
	if m.bookCache == nil {
		m.bookCache = make(map[motionSpriteKey]motionBookEntry, 8)
	}
	if e, ok := m.bookCache[key]; ok {
		m.spriteClock++
		e.used = m.spriteClock
		if e.surface != surface {
			purego.SyscallN(ioSurface.cfRetain, surface)
			if e.surface != 0 {
				purego.SyscallN(ioSurface.cfRelease, e.surface)
			}
			e.surface = surface
		}
		m.bookCache[key] = e
		return
	}
	aw, ah := grid.Size()
	bytes := uint64(aw) * uint64(ah) * 4
	if bytes > maxCachedMotionBookBytes {
		return
	}
	for len(m.bookCache) >= maxCachedMotionBooks || (len(m.bookCache) > 0 && m.bookCacheBytes+bytes > maxCachedMotionBookBytes) {
		m.evictLRUBookLocked()
	}
	purego.SyscallN(ioSurface.cfRetain, surface)
	m.spriteClock++
	m.bookCache[key] = motionBookEntry{surface: surface, grid: grid, bytes: bytes, used: m.spriteClock}
	m.bookCacheBytes += bytes
	m.addResident(key.spriteID, key.version)
}

// surfaceForSprite returns an IOSurface of src's pixels multiplied by key.col, from the cache when
// the sprite has a name, or 0 when none can be made. The cache owns the surface of a cached named
// sprite; the caller releases an uncached one's.
func (m *motionManager) surfaceForSprite(key motionSpriteKey, src *image.RGBA, colorSpace uintptr) uintptr {
	if m.spriteCache == nil {
		m.spriteCache = make(map[motionSpriteKey]motionSpriteEntry, 8)
	}
	if key.spriteID != 0 {
		if e, ok := m.spriteCache[key]; ok {
			m.spriteClock++
			e.used = m.spriteClock
			m.spriteCache[key] = e
			return e.surface
		}
	}
	surface := newTintedSurface(src, key.col, colorSpace)
	if surface == 0 {
		return 0
	}
	m.spritesBuilt++
	if key.spriteID != 0 {
		bytes := uint64(key.w) * uint64(key.h) * 4
		if bytes <= maxCachedSpriteBytes {
			for len(m.spriteCache) >= maxCachedLoopSprites || (len(m.spriteCache) > 0 && m.spriteCacheBytes+bytes > maxCachedSpriteBytes) {
				m.evictLRUSpriteLocked()
			}
			m.spriteClock++
			m.spriteCache[key] = motionSpriteEntry{surface: surface, bytes: bytes, used: m.spriteClock}
			m.spriteCacheBytes += bytes
			m.addResident(key.spriteID, key.version)
		}
	}
	return surface
}

type tintLUT struct {
	r, g, b, a [256]byte
}

func makeTintLUT(col color.NRGBA) tintLUT {
	var lut tintLUT
	cr := uint32(col.R)
	cg := uint32(col.G)
	cb := uint32(col.B)
	ca := uint32(col.A)
	for v := range uint32(256) {
		lut.r[v] = byte((v*cr*ca + 32512) / 65025)
		lut.g[v] = byte((v*cg*ca + 32512) / 65025)
		lut.b[v] = byte((v*cb*ca + 32512) / 65025)
		lut.a[v] = byte((v*ca + 127) / 255)
	}
	return lut
}

var untintedWhite = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}

func writeUntintedRowBGRA(dstRow, srcRow []byte) {
	n := len(srcRow)
	if n == 0 {
		return
	}
	_ = dstRow[n-1]
	for i := 0; i < n; i += 4 {
		sa := srcRow[i+3]
		if sa == 0 {
			dstRow[i+3] = 0
			dstRow[i+2] = 0
			dstRow[i+1] = 0
			dstRow[i+0] = 0
			continue
		}
		dstRow[i+3] = sa
		dstRow[i+2] = srcRow[i+0]
		dstRow[i+1] = srcRow[i+1]
		dstRow[i+0] = srcRow[i+2]
	}
}

func writeTintedRowBGRA(dstRow, srcRow []byte, lut *tintLUT) {
	n := len(srcRow)
	if n == 0 {
		return
	}
	_ = dstRow[n-1]
	for i := 0; i < n; i += 4 {
		sa := srcRow[i+3]
		if sa == 0 {
			dstRow[i+3] = 0
			dstRow[i+2] = 0
			dstRow[i+1] = 0
			dstRow[i+0] = 0
			continue
		}
		dstRow[i+3] = lut.a[sa]
		dstRow[i+2] = lut.r[srcRow[i+0]]
		dstRow[i+1] = lut.g[srcRow[i+1]]
		dstRow[i+0] = lut.b[srcRow[i+2]]
	}
}

// tintRGBAtoBGRA converts a w-by-h premultiplied RGBA region into premultiplied BGRA multiplied by
// col. It is bit-exact with the integer division formula for every pixel and tint.
func tintRGBAtoBGRA(dst, src []byte, w, h, dstStride, srcStride int, col color.NRGBA) {
	if col.A == 0 {
		clear(dst)
		return
	}
	rowBytes := w * 4
	if col == untintedWhite {
		for y := range h {
			writeUntintedRowBGRA(dst[y*dstStride:y*dstStride+rowBytes], src[y*srcStride:y*srcStride+rowBytes])
		}
		return
	}
	lut := makeTintLUT(col)
	for y := range h {
		writeTintedRowBGRA(dst[y*dstStride:y*dstStride+rowBytes], src[y*srcStride:y*srcStride+rowBytes], &lut)
	}
}

// packTintedFramesBGRA packs frames directly into dst (a BGRA buffer of g.Size() pixels with
// dstStride bytes per row), reproducing PackMotionFrames's 1-px repeated edge borders and tint
// multiplication bit-for-bit without allocating an intermediate RGBA atlas.
func packTintedFramesBGRA(dst []byte, dstStride int, frames []*image.RGBA, g graphicsdriver.MotionFrameGrid, col color.NRGBA) {
	if col.A == 0 {
		clear(dst)
		return
	}
	white := col == untintedWhite
	var lut tintLUT
	if !white {
		lut = makeTintLUT(col)
	}
	rowBytes := g.W * 4
	cellRowLen := (g.W + 2) * 4
	for i, f := range frames {
		x0, y0 := g.Origin(i)
		for y := range g.H {
			srcRow := f.Pix[y*f.Stride : y*f.Stride+rowBytes]
			cellStart := (y0+y)*dstStride + 4*(x0-1)
			cellRow := dst[cellStart : cellStart+cellRowLen]
			interior := cellRow[4 : 4+rowBytes]
			if white {
				writeUntintedRowBGRA(interior, srcRow)
			} else {
				writeTintedRowBGRA(interior, srcRow, &lut)
			}
			// Repeat left and right edge pixels of the tinted row.
			copy(cellRow[:4], interior[:4])
			copy(cellRow[4+rowBytes:cellRowLen], interior[rowBytes-4:rowBytes])
		}
		// Repeat the first and last rows (corners included) into the top and bottom 1-px borders.
		first := y0*dstStride + 4*(x0-1)
		last := (y0+g.H-1)*dstStride + 4*(x0-1)
		copy(dst[first-dstStride:first-dstStride+cellRowLen], dst[first:first+cellRowLen])
		copy(dst[last+dstStride:last+dstStride+cellRowLen], dst[last:last+cellRowLen])
	}
	// Clear any unused trailing grid cells so dst is deterministic even if the backing buffer was
	// not pre-zeroed.
	totalCells := g.Cols * g.Rows
	for i := len(frames); i < totalCells; i++ {
		cx := (i % g.Cols) * (g.W + 2)
		cy := (i / g.Cols) * (g.H + 2)
		for y := range g.H + 2 {
			off := (cy+y)*dstStride + 4*cx
			clear(dst[off : off+cellRowLen])
		}
	}
}

// newTintedFramesSurface packs frames directly into a newly allocated BGRA IOSurface matching
// PackMotionFrames's grid and 1-px repeated edge borders, tinted by col. It returns 0 on failure;
// the caller releases the returned IOSurface.
func newTintedFramesSurface(frames []*image.RGBA, g graphicsdriver.MotionFrameGrid, col color.NRGBA, colorSpace uintptr) uintptr {
	aw, ah := g.Size()
	if aw <= 0 || ah <= 0 || g.W <= 0 || g.H <= 0 || len(frames) == 0 || len(frames) > g.Count || loadIOSurface() != nil {
		return 0
	}
	for _, f := range frames {
		if !spriteHasPixels(f) {
			return 0
		}
		if sz := f.Bounds().Size(); sz.X != g.W || sz.Y != g.H {
			return 0
		}
	}
	io := &ioSurface
	if colorSpace == 0 {
		colorSpace = io.kSRGB
	}
	surface := newBGRASurface(aw, ah, colorSpace)
	if surface == 0 {
		return 0
	}
	if r, _, _ := purego.SyscallN(io.lock, surface, 0, 0); int32(r) != 0 {
		purego.SyscallN(io.cfRelease, surface)
		return 0
	}
	base, _, _ := purego.SyscallN(io.baseAddress, surface)
	stride, _, _ := purego.SyscallN(io.bytesPerRow, surface)
	if base == 0 || int(stride) < aw*4 {
		purego.SyscallN(io.unlock, surface, 0, 0)
		purego.SyscallN(io.cfRelease, surface)
		return 0
	}
	dst := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), (ah-1)*int(stride)+aw*4)
	packTintedFramesBGRA(dst, int(stride), frames, g, col)
	purego.SyscallN(io.unlock, surface, 0, 0)
	return surface
}

// newTintedSurface returns an IOSurface of src's pixels multiplied by col, whose colors are of
// the color space that the CFString colorSpace names, sRGB for none. It returns 0 when none can
// be made; the caller releases what it returns.
//
// A layer shows an IOSurface as the window server has it, which matches its colors to the
// display on the GPU. A CGImage it would first draw again in this process, to convert its colors
// on the CPU, and keep two copies more of.
func newTintedSurface(src *image.RGBA, col color.NRGBA, colorSpace uintptr) uintptr {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || !spriteHasPixels(src) || loadIOSurface() != nil {
		return 0
	}
	io := &ioSurface
	if colorSpace == 0 {
		colorSpace = io.kSRGB
	}
	surface := newBGRASurface(w, h, colorSpace)
	if surface == 0 {
		return 0
	}
	if r, _, _ := purego.SyscallN(io.lock, surface, 0, 0); int32(r) != 0 {
		purego.SyscallN(io.cfRelease, surface)
		return 0
	}
	base, _, _ := purego.SyscallN(io.baseAddress, surface)
	stride, _, _ := purego.SyscallN(io.bytesPerRow, surface)
	if base == 0 || int(stride) < w*4 {
		purego.SyscallN(io.unlock, surface, 0, 0)
		purego.SyscallN(io.cfRelease, surface)
		return 0
	}
	// The surface's memory is not Go's: the address is taken as a pointer where it is used.
	dst := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), (h-1)*int(stride)+w*4)
	// Premultiplied BGRA of the source multiplied by the tint col. A white premultiplied alpha
	// mask (r==g==b==a) comes out as the tint by its alpha, and a sprite of many colors keeps
	// its own.
	tintRGBAtoBGRA(dst, src.Pix, w, h, int(stride), src.Stride, col)
	purego.SyscallN(io.unlock, surface, 0, 0)
	return surface
}

// evictLRUSpriteLocked releases the least recently used cached sprite. A layer showing it keeps
// its own reference.
func (m *motionManager) evictLRUSpriteLocked() {
	var (
		oldest motionSpriteKey
		found  bool
		used   uint64
	)
	for k, e := range m.spriteCache {
		if !found || e.used < used {
			oldest, used, found = k, e.used, true
		}
	}
	if !found {
		return
	}
	e := m.spriteCache[oldest]
	if e.surface != 0 {
		purego.SyscallN(ioSurface.cfRelease, e.surface)
	}
	m.spriteCacheBytes -= e.bytes
	m.removeResident(oldest.spriteID, oldest.version)
	delete(m.spriteCache, oldest)
}

// evictLRUBookLocked releases the least recently used cached flip-book atlas. A layer showing it
// keeps its own reference.
func (m *motionManager) evictLRUBookLocked() {
	var (
		oldest motionSpriteKey
		found  bool
		used   uint64
	)
	for k, e := range m.bookCache {
		if !found || e.used < used {
			oldest, used, found = k, e.used, true
		}
	}
	if !found {
		return
	}
	e := m.bookCache[oldest]
	if e.surface != 0 {
		purego.SyscallN(ioSurface.cfRelease, e.surface)
	}
	m.bookCacheBytes -= e.bytes
	m.removeResident(oldest.spriteID, oldest.version)
	delete(m.bookCache, oldest)
}

// applyLocked reconciles Core Animation sublayers onto hostLayer inside an
// active CATransaction (disableActions=true).
func (m *motionManager) applyLocked(hostLayer objc.ID, pxW, pxH int, colorSpace uintptr) {
	if !m.dirty && pxW == m.lastPxW && pxH == m.lastPxH {
		return
	}
	if !m.dirty && len(m.slots) == 0 {
		m.lastPxW, m.lastPxH = pxW, pxH
		return
	}
	if err := loadCALoops(); err != nil {
		return
	}
	// An autorelease pool is its thread's: the goroutine stays on this one until it is released.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()

	m.dirty = false
	m.lastPxW, m.lastPxH = pxW, pxH
	if len(m.pending) == 0 {
		for _, s := range m.slots {
			s.destroy()
		}
		clear(m.slots)
		m.slots = m.slots[:0]
		if m.root != 0 {
			cocoa.MsgSend0(m.root, sel_removeFromSuperlayer)
			cocoa.MsgSend0(m.root, sel_release)
			m.root = 0
		}
		m.rootBoundsSet = false
		m.rootBounds = cgRect{}
		return
	}
	cs := m.colorSpaceLocked(colorSpace)

	// Determine coordinate mapping from physical pixels to hostLayer's points.
	bounds := objc.Send[cgRect](hostLayer, sel_bounds)
	scale := m.pending[0].scale
	if scale <= 0 {
		scale = 1
	}
	if bounds.Size.Width <= 0 || bounds.Size.Height <= 0 {
		if pxW > 0 && pxH > 0 {
			bounds = cgRect{Size: cocoa.CGSize{Width: float64(pxW) / scale, Height: float64(pxH) / scale}}
		}
	}
	sx, sy := 1.0/scale, 1.0/scale
	if pxW > 0 && pxH > 0 && bounds.Size.Width > 0 && bounds.Size.Height > 0 {
		sx = bounds.Size.Width / float64(pxW)
		sy = bounds.Size.Height / float64(pxH)
	}

	rootCreated := false
	if m.root == 0 {
		m.root = objc.ID(cocoa.MsgSend0(objc.ID(class_CALayer), sel_layer))
		cocoa.MsgSend0(m.root, sel_retain)
		cocoa.MsgSend1(m.root, sel_setGeometryFlipped, 1)
		cocoa.MsgSend1(m.root, sel_setMasksToBounds, 1)
		cocoa.MsgSend1(hostLayer, sel_addSublayer, uintptr(m.root))
		rootCreated = true
	}
	if rootCreated || !m.rootBoundsSet || m.rootBounds != bounds {
		m.root.Send(sel_setFrame, bounds)
		m.rootBounds = bounds
		m.rootBoundsSet = true
		m.rootFramesSet++
	}

	// Index existing slots by ID so scrolling/resizing reuses live layers and animations.
	byID := make(map[uint64]*motionSlot, len(m.slots))
	for _, s := range m.slots {
		if s.id != 0 {
			if _, dup := byID[s.id]; !dup {
				byID[s.id] = s
			}
		}
	}
	nextSlots := make([]*motionSlot, 0, len(m.pending))
	used := make(map[*motionSlot]bool, len(m.pending))
	// placed are the slots of this pass by ID, which the layers in them look their parent up in.
	placed := make(map[uint64]*motionSlot, len(m.pending))

	for i := range m.pending {
		l := &m.pending[i]
		var parent *motionSlot
		if l.parent != 0 {
			if parent = placed[l.parent]; parent == nil {
				continue
			}
		}
		var slot *motionSlot
		if l.id != 0 {
			if existing, ok := byID[l.id]; ok && !used[existing] {
				slot = existing
			}
		} else if i < len(m.slots) && m.slots[i].id == 0 && !used[m.slots[i]] {
			slot = m.slots[i]
		}
		if slot == nil {
			clipL := objc.ID(cocoa.MsgSend0(objc.ID(class_CALayer), sel_layer))
			cocoa.MsgSend0(clipL, sel_retain)
			contentL := objc.ID(cocoa.MsgSend0(objc.ID(class_CALayer), sel_layer))
			cocoa.MsgSend0(contentL, sel_retain)
			cocoa.MsgSend1(contentL, sel_setAllowsGroupOpacity, 1)
			cocoa.MsgSend1(clipL, sel_addSublayer, uintptr(contentL))
			slot = &motionSlot{clipLayer: clipL, contentLayer: contentL}
			m.slotsMade++
		}
		slot.id = l.id
		used[slot] = true
		nextSlots = append(nextSlots, slot)
		if l.id != 0 {
			placed[l.id] = slot
		}
		if !slot.attached || slot.parent != parent {
			// addSublayer takes the layer out of the one it was in.
			super := m.root
			if parent != nil {
				super = parent.contentLayer
			}
			cocoa.MsgSend1(super, sel_addSublayer, uintptr(slot.clipLayer))
			slot.attached, slot.parent = true, parent
		}
		// Later in the list is nearer the viewer, among the layers of one parent.
		zPos := float64(i)
		if !slot.geomSet || slot.zPosition != zPos {
			slot.clipLayer.Send(sel_setZPosition, zPos)
			slot.zPosition = zPos
			m.geomPropsSet++
		}

		// No clip, radius or fade leaves the layer clipped by what holds it alone (m.root
		// masks to the surface), so a hop or a turned corner is never cut to the frame.
		hasClip := !l.clip.Empty() || l.clipRadius > 0 || l.clipFade != (graphicsdriver.MotionInsets{})
		if !slot.geomSet || slot.hasClip != hasClip {
			cocoa.MsgSend1(slot.clipLayer, sel_setMasksToBounds, boolToUintptr(hasClip))
			slot.hasClip = hasClip
			m.geomPropsSet++
		}
		var clipPx image.Rectangle
		var clipFrame cgRect
		if hasClip {
			clipPx = l.clip
			if clipPx.Empty() {
				clipPx = l.frame
			}
			clipFrame = cgRect{
				Origin: cgPoint{X: float64(clipPx.Min.X) * sx, Y: float64(clipPx.Min.Y) * sy},
				Size:   cocoa.CGSize{Width: float64(clipPx.Dx()) * sx, Height: float64(clipPx.Dy()) * sy},
			}
		}
		if !slot.geomSet || slot.clipFrame != clipFrame {
			slot.clipLayer.Send(sel_setFrame, clipFrame)
			slot.clipFrame = clipFrame
			m.geomPropsSet++
		}
		clipRadius := float64(l.clipRadius) * sx
		if !slot.geomSet || slot.clipRadius != clipRadius {
			slot.clipLayer.Send(sel_setCornerRadius, clipRadius)
			slot.clipRadius = clipRadius
			m.geomPropsSet++
		}
		var fade motionFade
		if l.clipFade != (graphicsdriver.MotionInsets{}) {
			fade = motionFade{l.clipFade, clipPx.Size(), clipFrame.Size}
		}
		if slot.fade != fade {
			cocoa.MsgSend1(slot.clipLayer, sel_setMask, uintptr(fade.mask()))
			slot.fade = fade
		}

		// The content layer is placed by its anchor, the point its transform leaves alone, as
		// a frame means nothing on a layer that is turned or scaled. A layer with no width or
		// height has no anchor to speak of: its own coordinates are moved instead, so that the
		// layers in it still turn about the same point.
		w := max(float64(l.frame.Dx()), 0) * sx
		h := max(float64(l.frame.Dy()), 0) * sy
		ax, ay := float64(l.anchorX)*sx, float64(l.anchorY)*sy
		var contentBounds cgRect
		var anchor cgPoint
		contentBounds.Size = cocoa.CGSize{Width: w, Height: h}
		if w > 0 {
			anchor.X = ax / w
		} else {
			contentBounds.Origin.X = ax
		}
		if h > 0 {
			anchor.Y = ay / h
		} else {
			contentBounds.Origin.Y = ay
		}
		if !slot.geomSet || slot.contentBounds != contentBounds {
			slot.contentLayer.Send(sel_setBounds, contentBounds)
			slot.contentBounds = contentBounds
			m.geomPropsSet++
		}
		if !slot.geomSet || slot.anchor != anchor {
			slot.contentLayer.Send(sel_setAnchorPoint, anchor)
			slot.anchor = anchor
			m.geomPropsSet++
		}
		position := cgPoint{
			X: float64(l.frame.Min.X-clipPx.Min.X)*sx + ax,
			Y: float64(l.frame.Min.Y-clipPx.Min.Y)*sy + ay,
		}
		if !slot.geomSet || slot.position != position {
			slot.contentLayer.Send(sel_setPosition, position)
			slot.position = position
			m.geomPropsSet++
		}
		layerScale := l.scale
		if layerScale <= 0 {
			layerScale = scale
		}
		if !slot.geomSet || slot.contentsScale != layerScale {
			slot.contentLayer.Send(sel_setContentsScale, layerScale)
			slot.contentsScale = layerScale
			m.geomPropsSet++
		}
		slot.geomSet = true

		// Update content only when visual identity changes.
		ck := motionContentKey{kind: l.kind}
		switch l.kind {
		case graphicsdriver.MotionRect:
			ck.col = l.col
			ck.cornerRadius = float64(l.cornerRadius) * sx
		case graphicsdriver.MotionSprite:
			ck.sprite = motionSpriteKey{spriteID: l.spriteID, version: l.spriteVersion, w: l.spriteW, h: l.spriteH, col: motionTint(l.col)}
			if l.spriteID == 0 {
				ck.spriteSum = l.spriteSum
			}
		case graphicsdriver.MotionFrames:
			ck.sprite = motionSpriteKey{spriteID: l.spriteID, version: l.spriteVersion, w: l.grid.W, h: l.grid.H, col: motionTint(l.col), frames: l.grid.Count}
			if l.spriteID == 0 {
				ck.spriteSum = l.spriteSum
			}
			ck.book = l.book
		}
		if !slot.hasContent || slot.content != ck {
			switch l.kind {
			case graphicsdriver.MotionFrames:
				// The layer shows the book's own image, whose colors are the swap chain's.
				if colorSpace != 0 {
					purego.SyscallN(ioSurface.setValue, l.book, ioSurface.kColorSpace, colorSpace)
				}
				if l.spriteID != 0 {
					m.cacheBookSurfaceLocked(ck.sprite, l.grid, l.book)
				}
				cocoa.MsgSend1(slot.contentLayer, sel_setBackgroundColor, 0)
				slot.contentLayer.Send(sel_setCornerRadius, float64(0))
				cocoa.MsgSend1(slot.contentLayer, sel_setContents, l.book)
			case graphicsdriver.MotionSprite:
				if l.surface != 0 {
					if colorSpace != 0 {
						purego.SyscallN(ioSurface.setValue, l.surface, ioSurface.kColorSpace, colorSpace)
					}
					m.cacheSpriteSurfaceLocked(ck.sprite, l.surface)
					cocoa.MsgSend1(slot.contentLayer, sel_setBackgroundColor, 0)
					slot.contentLayer.Send(sel_setCornerRadius, float64(0))
					cocoa.MsgSend1(slot.contentLayer, sel_setContents, l.surface)
				} else {
					surface := m.surfaceForSprite(ck.sprite, l.sprite, colorSpace)
					cocoa.MsgSend1(slot.contentLayer, sel_setBackgroundColor, 0)
					slot.contentLayer.Send(sel_setCornerRadius, float64(0))
					cocoa.MsgSend1(slot.contentLayer, sel_setContents, surface)
					if surface != 0 {
						_, cached := m.spriteCache[ck.sprite]
						if ck.sprite.spriteID == 0 || !cached {
							purego.SyscallN(ioSurface.cfRelease, surface)
						}
					}
				}
			case graphicsdriver.MotionRect:
				cocoa.MsgSend1(slot.contentLayer, sel_setContents, 0)
				comps := [4]float64{
					float64(l.col.R) / 255.0,
					float64(l.col.G) / 255.0,
					float64(l.col.B) / 255.0,
					float64(l.col.A) / 255.0,
				}
				col := cgColorCreate(cs, &comps[0])
				runtime.KeepAlive(comps)
				cocoa.MsgSend1(slot.contentLayer, sel_setBackgroundColor, col)
				if col != 0 {
					cgColorRelease(col)
				}
				slot.contentLayer.Send(sel_setCornerRadius, ck.cornerRadius)
			default:
				cocoa.MsgSend1(slot.contentLayer, sel_setContents, 0)
				cocoa.MsgSend1(slot.contentLayer, sel_setBackgroundColor, 0)
				slot.contentLayer.Send(sel_setCornerRadius, float64(0))
			}
			slot.content = ck
			slot.hasContent = true
			m.contentsSet++
		}

		m.applyTracks(slot, l, sx, sy)
	}

	// Tear down any slots no longer present.
	for _, s := range m.slots {
		if !used[s] {
			s.destroy()
		}
	}
	m.slots = nextSlots
}

// applyTracks makes slot's content layer have l's tracks: a property changes only when its track
// does, so a layer that moves or is given again keeps its animations where they are.
func (m *motionManager) applyTracks(slot *motionSlot, l *motionLayer, sx, sy float64) {
	var want [graphicsdriver.MotionPropertyCount]*motionTrack
	for j := range l.tracks {
		want[l.tracks[j].prop] = &l.tracks[j]
	}
	m.applyFrame(slot, l, want[graphicsdriver.MotionFrame])
	// Pass 1: remove animations and restore rest values for properties no longer present.
	// Removals must run before active tracks so removing MotionScaleX/Y does not overwrite
	// a newly applied MotionScale (which precedes them in enum order) on CALayer.transform.
	for p, t := range want {
		prop := graphicsdriver.MotionProperty(p)
		if prop == graphicsdriver.MotionFrame || t != nil {
			continue
		}
		cur := &slot.tracks[p]
		if cur.state == trackAtRest {
			continue
		}
		if cur.state == trackAnimated {
			slot.contentLayer.Send(sel_removeAnimationForKey, nsMotionAnimKeys[p])
		}
		setLayerProperty(slot.contentLayer, prop, float64(prop.Rest()))
		*cur = appliedTrack{}
	}
	// Pass 2: apply all active constant and animated tracks.
	for p, t := range want {
		prop := graphicsdriver.MotionProperty(p)
		if prop == graphicsdriver.MotionFrame || t == nil {
			continue
		}
		// A translation is in pixels, the layer's in points.
		unit := 1.0
		switch prop {
		case graphicsdriver.MotionTranslateX:
			unit = sx
		case graphicsdriver.MotionTranslateY:
			unit = sy
		}
		cur := &slot.tracks[p]
		if t.constant() {
			v := float64(t.values[0]) * unit
			if cur.state == trackConstant && cur.value == v {
				continue
			}
			if cur.state == trackAnimated {
				slot.contentLayer.Send(sel_removeAnimationForKey, nsMotionAnimKeys[p])
			}
			setLayerProperty(slot.contentLayer, prop, v)
			*cur = appliedTrack{state: trackConstant, value: v}
			m.constantsSet++
			continue
		}
		if cur.state == trackAnimated && cur.unit == unit && cur.track.begin == t.begin && cur.track.sameShape(t) {
			continue
		}
		if cur.state == trackConstant {
			setLayerProperty(slot.contentLayer, prop, float64(prop.Rest()))
		}
		// Adding under the same key replaces the animation that was there.
		slot.contentLayer.Send(sel_addAnimationForKey, buildMotionAnimation(t, unit), nsMotionAnimKeys[p])
		*cur = appliedTrack{state: trackAnimated, track: *t, unit: unit}
		m.animationsSet++
	}
}

// applyFrame makes slot's content layer show the frame of l's flip book that t says, or the first
// with no track: the part of the one image that the frame is. A layer of anything else shows the
// whole of what it has.
func (m *motionManager) applyFrame(slot *motionSlot, l *motionLayer, t *motionTrack) {
	p := graphicsdriver.MotionFrame
	cur := &slot.tracks[p]
	var grid graphicsdriver.MotionFrameGrid
	if l.kind == graphicsdriver.MotionFrames {
		grid = l.grid
	} else {
		t = nil
	}
	if t != nil && !t.constant() {
		if cur.state == trackAnimated && cur.grid == grid && cur.track.begin == t.begin && cur.track.sameShape(t) {
			return
		}
		// At rest, before a track that does not hold begins and after it ends, the first frame
		// shows.
		slot.contentLayer.Send(sel_setContentsRect, motionFrameRect(grid, 0))
		slot.contentLayer.Send(sel_addAnimationForKey, buildFrameAnimation(t, grid), nsMotionAnimKeys[p])
		*cur = appliedTrack{state: trackAnimated, track: *t, grid: grid}
		m.animationsSet++
		return
	}
	state, frame := uint8(trackAtRest), 0.0
	if t != nil {
		state, frame = trackConstant, float64(t.values[0])
	}
	if cur.state == state && cur.grid == grid && cur.value == frame {
		return
	}
	if cur.state == trackAnimated {
		slot.contentLayer.Send(sel_removeAnimationForKey, nsMotionAnimKeys[p])
	}
	slot.contentLayer.Send(sel_setContentsRect, motionFrameRect(grid, int(frame)))
	*cur = appliedTrack{state: state, value: frame, grid: grid}
	if t != nil {
		m.constantsSet++
	}
}

// motionFrameRect returns the part frame i of g is of the one image, as a layer's contentsRect
// has it: the image is 1 wide and 1 high. No grid is the whole image.
func motionFrameRect(g graphicsdriver.MotionFrameGrid, i int) cgRect {
	if g.Count == 0 {
		return cgRect{Size: cocoa.CGSize{Width: 1, Height: 1}}
	}
	aw, ah := g.Size()
	x, y := g.Origin(i)
	return cgRect{
		Origin: cgPoint{X: float64(x) / float64(aw), Y: float64(y) / float64(ah)},
		Size:   cocoa.CGSize{Width: float64(g.W) / float64(aw), Height: float64(g.H) / float64(ah)},
	}
}

// buildFrameAnimation returns an autoreleased animation of t, a track of MotionFrame whose values
// are the frames a pass shows and whose times are when each begins to: an animation that jumps
// from each part of the image to the next.
func buildFrameAnimation(t *motionTrack, g graphicsdriver.MotionFrameGrid) objc.ID {
	// The last value is the one before it over again, at the end of the pass: Core Animation
	// takes one time more than values for an animation that jumps.
	nsValues := make([]objc.ID, len(t.values)-1)
	for i := range nsValues {
		nsValues[i] = objc.ID(class_NSValue).Send(sel_valueWithRect, motionFrameRect(g, int(t.values[i])))
	}
	nsTimes := make([]objc.ID, len(t.times))
	for i, at := range t.times {
		nsTimes[i] = nsNumber(float64(at))
	}
	anim := objc.ID(class_CAKeyframeAnimation).Send(sel_animationWithKeyPath, nsMotionKeyPaths[t.prop])
	anim.Send(sel_setValues, nsArray(nsValues...))
	anim.Send(sel_setKeyTimes, nsArray(nsTimes...))
	anim.Send(sel_setCalculationMode, nsCalculationDiscrete)
	setMotionTiming(anim, t)
	return anim
}

// setLayerProperty sets the value layer has for prop when no animation says otherwise.
func setLayerProperty(layer objc.ID, prop graphicsdriver.MotionProperty, v float64) {
	if prop == graphicsdriver.MotionOpacity {
		layer.Send(sel_setOpacity, float32(v))
		return
	}
	layer.Send(sel_setValueForKeyPath, nsNumber(v), nsMotionKeyPaths[prop])
}

func nsNumber(v float64) objc.ID {
	return objc.ID(class_NSNumber).Send(sel_numberWithDouble, v)
}

func nsArray(items ...objc.ID) objc.ID {
	if len(items) == 0 {
		return objc.ID(class_NSArray).Send(sel_arrayWithObjectsCount, uintptr(0), uintptr(0))
	}
	arr := objc.ID(class_NSArray).Send(sel_arrayWithObjectsCount, unsafe.Pointer(&items[0]), uintptr(len(items)))
	runtime.KeepAlive(items)
	return arr
}

// motionStepEnd is how long before the end of a pass, as a part of it, a step to the last value is
// taken. Core Animation works out what a track that holds stays at from a moment just short of
// the end of its last pass, when a step at the very end has not been taken yet.
const motionStepEnd = 1e-6

// motionKeys writes t out as Core Animation takes a keyframe animation: values scaled by unit,
// their times, and one timing function fewer. A step is two keys at one time, the value held up
// to it and the value jumped to.
func motionKeys(t *motionTrack, unit float64) (values, times []float64, eases []graphicsdriver.MotionEase) {
	values = append(values, float64(t.values[0])*unit)
	times = append(times, float64(t.times[0]))
	for i, e := range t.eases {
		next, at := float64(t.values[i+1])*unit, float64(t.times[i+1])
		if e.Kind == graphicsdriver.MotionStep {
			jump := at
			if at >= 1 {
				jump = max(times[len(times)-1], 1-motionStepEnd)
			}
			values = append(values, values[len(values)-1], next)
			times = append(times, jump, jump)
			eases = append(eases, graphicsdriver.MotionEase{}, graphicsdriver.MotionEase{})
			if jump < at {
				values = append(values, next)
				times = append(times, at)
				eases = append(eases, graphicsdriver.MotionEase{})
			}
			continue
		}
		values = append(values, next)
		times = append(times, at)
		eases = append(eases, e)
	}
	return values, times, eases
}

// buildMotionAnimation returns an autoreleased animation of t, which starts at t.begin on the
// host's clock whenever it is added.
func buildMotionAnimation(t *motionTrack, unit float64) objc.ID {
	values, times, eases := motionKeys(t, unit)
	nsValues := make([]objc.ID, len(values))
	nsTimes := make([]objc.ID, len(times))
	for i := range values {
		nsValues[i] = nsNumber(values[i])
		nsTimes[i] = nsNumber(times[i])
	}
	nsEases := make([]objc.ID, len(eases))
	for i, e := range eases {
		nsEases[i] = timingFuncLinear
		if e.Kind == graphicsdriver.MotionBezier {
			nsEases[i] = objc.ID(class_CAMediaTimingFunction).Send(sel_functionWithControlPoints, e.X1, e.Y1, e.X2, e.Y2)
		}
	}

	anim := objc.ID(class_CAKeyframeAnimation).Send(sel_animationWithKeyPath, nsMotionKeyPaths[t.prop])
	anim.Send(sel_setValues, nsArray(nsValues...))
	anim.Send(sel_setKeyTimes, nsArray(nsTimes...))
	anim.Send(sel_setTimingFunctions, nsArray(nsEases...))
	setMotionTiming(anim, t)
	return anim
}

// setMotionTiming gives anim t's duration, start, passes and what it does before and after them.
func setMotionTiming(anim objc.ID, t *motionTrack) {
	anim.Send(sel_setDuration, t.duration)
	anim.Send(sel_setBeginTime, t.begin)
	// With autoreverses, Core Animation counts a pass there and back as one.
	repeat := t.repeat
	if t.alternate {
		repeat /= 2
	}
	anim.Send(sel_setAutoreverses, t.alternate)
	anim.Send(sel_setRepeatCount, float32(min(repeat, math.MaxFloat32)))
	if t.hold {
		anim.Send(sel_setFillMode, nsFillModeBoth)
	} else {
		anim.Send(sel_setFillMode, nsFillModeRemoved)
	}
	// An animation that ended stays, to no effect unless it holds: the layer is not told, and
	// would otherwise take the track for one it never had.
	anim.Send(sel_setRemovedOnCompletion, false)
}

// A mask depends on the clip's size in both pixels and points, but not its position.
type motionFade struct {
	insets graphicsdriver.MotionInsets
	pixels image.Point
	size   cocoa.CGSize
}

func (f motionFade) mask() objc.ID {
	if f.pixels.X <= 0 || f.pixels.Y <= 0 {
		return 0
	}
	v := f.gradient(f.insets.Top, f.insets.Bottom, f.pixels.Y, cgPoint{X: .5}, cgPoint{X: .5, Y: 1})
	h := f.gradient(f.insets.Left, f.insets.Right, f.pixels.X, cgPoint{Y: .5}, cgPoint{X: 1, Y: .5})
	if v == 0 {
		return h
	}
	if h != 0 {
		v.Send(sel_setMask, h)
	}
	return v
}

// Sample each band independently so even a narrow fade on a long list has
// enough stops. Sixteen linear segments approximate smoothstep within 1/255.
func (f motionFade) gradient(first, last float32, length int, start, end cgPoint) objc.ID {
	if first == 0 && last == 0 {
		return 0
	}
	a, b := min(float64(first)/float64(length), 1), min(float64(last)/float64(length), 1)
	const steps = 16
	var stops [2 * (steps + 1)]float64
	for i := 0; i <= steps; i++ {
		t := float64(i) / steps
		stops[2*i], stops[2*i+1] = a*t, 1-b*t
	}
	slices.Sort(stops[:])
	positions := slices.Compact(stops[:])
	smooth := func(x, width float64) float64 {
		if x >= width {
			return 1
		}
		t := x / width
		return t * t * (3 - 2*t)
	}
	var colors, locations [len(stops)]objc.ID
	for i, x := range positions {
		alpha := smooth(x, a) * smooth(1-x, b)
		comps := [4]float64{0, 0, 0, alpha}
		colors[i] = objc.ID(cgColorCreate(sharedRGBSpace, &comps[0]))
		if colors[i] == 0 {
			for _, c := range colors[:i] {
				cgColorRelease(uintptr(c))
			}
			return 0
		}
		locations[i] = nsNumber(x)
	}
	layer := objc.ID(class_CAGradientLayer).Send(sel_layer)
	layer.Send(sel_setFrame, cgRect{Size: f.size})
	layer.Send(sel_setStartPoint, start)
	layer.Send(sel_setEndPoint, end)
	layer.Send(sel_setColors, nsArray(colors[:len(positions)]...))
	layer.Send(sel_setLocations, nsArray(locations[:len(positions)]...))
	for _, c := range colors[:len(positions)] {
		cgColorRelease(uintptr(c))
	}
	return layer
}
