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
func (s *Surface) SetLoops(loops []graphicsdriver.NativeLoop) bool {
	c := s.view.chain
	if c == nil {
		return false
	}
	return c.setLoops(loops)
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

	class_CABasicAnimation      objc.Class
	class_CAKeyframeAnimation   objc.Class
	class_CAMediaTimingFunction objc.Class
	class_NSNumber              objc.Class
	class_NSArray               objc.Class

	sel_addSublayer            = objc.RegisterName("addSublayer:")
	sel_removeFromSuperlayer   = objc.RegisterName("removeFromSuperlayer")
	sel_bounds                 = objc.RegisterName("bounds")
	sel_setFrame               = objc.RegisterName("setFrame:")
	sel_setGeometryFlipped     = objc.RegisterName("setGeometryFlipped:")
	sel_setMasksToBounds       = objc.RegisterName("setMasksToBounds:")
	sel_setCornerRadius        = objc.RegisterName("setCornerRadius:")
	sel_setContentsScale       = objc.RegisterName("setContentsScale:")
	sel_setBackgroundColor     = objc.RegisterName("setBackgroundColor:")
	sel_addAnimationForKey     = objc.RegisterName("addAnimation:forKey:")
	sel_removeAnimationForKey  = objc.RegisterName("removeAnimationForKey:")
	sel_animationWithKeyPath   = objc.RegisterName("animationWithKeyPath:")
	sel_setFromValue           = objc.RegisterName("setFromValue:")
	sel_setToValue             = objc.RegisterName("setToValue:")
	sel_setValues              = objc.RegisterName("setValues:")
	sel_setKeyTimes            = objc.RegisterName("setKeyTimes:")
	sel_setTimingFunctions     = objc.RegisterName("setTimingFunctions:")
	sel_setDuration            = objc.RegisterName("setDuration:")
	sel_setBeginTime           = objc.RegisterName("setBeginTime:")
	sel_setRepeatCount         = objc.RegisterName("setRepeatCount:")
	sel_setRemovedOnCompletion = objc.RegisterName("setRemovedOnCompletion:")
	sel_functionWithName       = objc.RegisterName("functionWithName:")
	sel_numberWithDouble       = objc.RegisterName("numberWithDouble:")
	sel_arrayWithObjectsCount  = objc.RegisterName("arrayWithObjects:count:")

	caCurrentMediaTime       func() float64
	cgColorCreate            func(cs uintptr, components *float64) uintptr
	cgColorRelease           func(c uintptr)
	cgColorSpaceCreateByName func(name uintptr) uintptr
	cgColorSpaceDeviceRGB    func() uintptr
	cgColorSpaceRelease      func(cs uintptr)
	cfDataCreate             func(allocator uintptr, bytes *byte, length int) uintptr
	cgDataProviderCFData     func(data uintptr) uintptr
	cgDataProviderRelease    func(p uintptr)
	cgImageCreate            func(w, h, bpc, bpp, bpr uintptr, cs uintptr, bitmapInfo uint32, prov uintptr, decode uintptr, shouldInterpolate bool, intent uint32) uintptr
	cgImageRelease           func(img uintptr)
	cfReleaseFn              func(ref uintptr)

	// Cached NSString keys (retained for process lifetime).
	nsKeyLoopAnim     objc.ID
	nsKeyRotZ         objc.ID
	nsKeyOpacity      objc.ID
	nsKeyTransY       objc.ID
	nsTimingEaseInOut objc.ID
	sharedRGBSpace    uintptr
)

const (
	cgImageAlphaPremultipliedLast = 1
	cgBitmapByteOrder32Big        = 4 << 12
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
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			caLoopErr = err
			return
		}
		class_CABasicAnimation = objc.GetClass("CABasicAnimation")
		class_CAKeyframeAnimation = objc.GetClass("CAKeyframeAnimation")
		class_CAMediaTimingFunction = objc.GetClass("CAMediaTimingFunction")
		class_NSNumber = objc.GetClass("NSNumber")
		class_NSArray = objc.GetClass("NSArray")
		if class_CABasicAnimation == 0 || class_CAKeyframeAnimation == 0 || class_CAMediaTimingFunction == 0 || class_NSNumber == 0 || class_NSArray == 0 {
			caLoopErr = errors.New("metal: Core Animation classes unavailable")
			return
		}

		purego.RegisterLibFunc(&caCurrentMediaTime, qc, "CACurrentMediaTime")
		purego.RegisterLibFunc(&cgColorCreate, cg, "CGColorCreate")
		purego.RegisterLibFunc(&cgColorRelease, cg, "CGColorRelease")
		purego.RegisterLibFunc(&cgColorSpaceCreateByName, cg, "CGColorSpaceCreateWithName")
		purego.RegisterLibFunc(&cgColorSpaceDeviceRGB, cg, "CGColorSpaceCreateDeviceRGB")
		purego.RegisterLibFunc(&cgColorSpaceRelease, cg, "CGColorSpaceRelease")
		purego.RegisterLibFunc(&cfDataCreate, cf, "CFDataCreate")
		purego.RegisterLibFunc(&cgDataProviderCFData, cg, "CGDataProviderCreateWithCFData")
		purego.RegisterLibFunc(&cgDataProviderRelease, cg, "CGDataProviderRelease")
		purego.RegisterLibFunc(&cgImageCreate, cg, "CGImageCreate")
		purego.RegisterLibFunc(&cgImageRelease, cg, "CGImageRelease")
		purego.RegisterLibFunc(&cfReleaseFn, cf, "CFRelease")

		nsKeyLoopAnim = cocoa.NSString_alloc().InitWithUTF8String("ggfx.loop").ID
		nsKeyRotZ = cocoa.NSString_alloc().InitWithUTF8String("transform.rotation.z").ID
		nsKeyOpacity = cocoa.NSString_alloc().InitWithUTF8String("opacity").ID
		nsKeyTransY = cocoa.NSString_alloc().InitWithUTF8String("transform.translation.y").ID
		nsTimingEaseInOut = cocoa.NSString_alloc().InitWithUTF8String("easeInEaseOut").ID
		sharedRGBSpace = cgColorSpaceDeviceRGB()
	})
	return caLoopErr
}

type loopAnimKey struct {
	kind       graphicsdriver.NativeLoopKind
	period     time.Duration
	minOpacity float32
	hopPt      float64
}

type loopSpriteKey struct {
	spriteID uint64
	w, h     int
	col      color.NRGBA
}

type loopContentKey struct {
	hasSprite bool
	sprite    loopSpriteKey
	// spriteSum is the sprite's content hash, set only when SpriteID == 0: an unkeyed sprite is
	// identified by its pixels, so new pixels in a reused buffer refresh the layer and the same
	// pixels in a new buffer do not.
	spriteSum    uint64
	col          color.NRGBA
	cornerRadius float64
}

// pendingLoop is a NativeLoop as SetLoops saw it. Sprite points at a copy the loopManager owns,
// since the caller may reuse its image as soon as SetLoops returns while the copy is read later,
// at the next present, on the rendering or the main thread.
type pendingLoop struct {
	graphicsdriver.NativeLoop
	// spriteSum is the content hash of Sprite's pixels, 0 when Sprite is nil.
	spriteSum uint64
}

// loopSpriteSeed seeds the content hash of loop sprites.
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

// loopSpriteEntry is a cached CGImageRef and when it was last used, for LRU eviction.
type loopSpriteEntry struct {
	img  uintptr
	used uint64
}

// loopSlot holds the retained Core Animation clip + content CALayer pair for
// one active NativeLoop.
type loopSlot struct {
	id           uint64
	clipLayer    objc.ID
	contentLayer objc.ID
	anim         loopAnimKey
	hasAnim      bool
	content      loopContentKey
	hasContent   bool
}

func (s *loopSlot) destroy() {
	if s.contentLayer != 0 {
		s.contentLayer.Send(sel_removeAnimationForKey, nsKeyLoopAnim)
		s.contentLayer.Send(sel_removeFromSuperlayer)
		s.contentLayer.Send(sel_release)
		s.contentLayer = 0
	}
	if s.clipLayer != 0 {
		s.clipLayer.Send(sel_removeFromSuperlayer)
		s.clipLayer.Send(sel_release)
		s.clipLayer = 0
	}
}

// loopManager owns the flipped container sublayer, active loop sublayers, and
// cached CGImageRef sprites for a swapChain. All methods are called with
// swapChain.mu held.
type loopManager struct {
	root    objc.ID
	pending []pendingLoop
	// dirty reports that pending differs from what the layers show, so the next applyLocked
	// rebuilds them.
	dirty       bool
	lastPxW     int
	lastPxH     int
	cgSpace     uintptr // CGColorSpaceRef matching swapChain.colorSpace
	cgSpaceName uintptr
	slots       []*loopSlot
	// spriteCache holds the CGImageRefs of keyed sprites (SpriteID != 0), retained until evicted
	// least recently used first or cleared; spriteClock orders their uses.
	spriteCache map[loopSpriteKey]loopSpriteEntry
	spriteClock uint64
}

// setPending records loops for the next applyLocked. It copies each sprite's pixels, reusing the
// copy already pending for identical pixels, so the caller may reuse its images at once.
func (m *loopManager) setPending(loops []graphicsdriver.NativeLoop) {
	if len(loops) == 0 {
		if len(m.pending) > 0 || len(m.slots) > 0 {
			clear(m.pending)
			m.pending = m.pending[:0]
			m.dirty = true
		}
		return
	}
	prev := m.pending
	next := make([]pendingLoop, len(loops))
	for i, lp := range loops {
		next[i].NativeLoop = lp
		if lp.Sprite == nil {
			continue
		}
		sum := loopSpriteSum(lp.Sprite)
		next[i].spriteSum = sum
		var owned *image.RGBA
		for _, p := range prev {
			if p.Sprite != nil && p.spriteSum == sum && p.Sprite.Bounds().Size() == lp.Sprite.Bounds().Size() {
				owned = p.Sprite
				break
			}
		}
		if owned == nil {
			owned = cloneLoopSprite(lp.Sprite)
		}
		next[i].Sprite = owned
	}
	m.pending = next
	m.dirty = true
}

// clearLocked forgets the pending loops and tears down every layer and cached sprite, for a swap
// chain released for good.
func (m *loopManager) clearLocked() {
	clear(m.pending)
	m.pending = m.pending[:0]
	m.dirty = false
	m.destroyLayersLocked()
}

// dropLayersLocked tears down every layer and cached sprite, for a swap chain whose window is no
// longer shown, but keeps the pending loops and marks them dirty: the first present after the
// window returns applies them again, as SetLoops is not called again for loops that did not
// change.
func (m *loopManager) dropLayersLocked() {
	m.destroyLayersLocked()
	m.dirty = len(m.pending) > 0
}

// destroyLayersLocked removes and releases the root layer, the slots' layers, the cached sprites
// and the color space. Callers run it inside a CATransaction with actions disabled.
func (m *loopManager) destroyLayersLocked() {
	m.lastPxW, m.lastPxH = 0, 0
	if len(m.slots) == 0 && m.root == 0 && len(m.spriteCache) == 0 && m.cgSpace == 0 {
		return
	}
	pool := cocoa.NSAutoreleasePool_new()
	defer pool.Release()
	for _, s := range m.slots {
		s.destroy()
	}
	clear(m.slots)
	m.slots = m.slots[:0]
	if m.root != 0 {
		m.root.Send(sel_removeFromSuperlayer)
		m.root.Send(sel_release)
		m.root = 0
	}
	for k, e := range m.spriteCache {
		if e.img != 0 {
			cgImageRelease(e.img)
		}
		delete(m.spriteCache, k)
	}
	if m.cgSpace != 0 {
		cgColorSpaceRelease(m.cgSpace)
		m.cgSpace = 0
		m.cgSpaceName = 0
	}
}

func (m *loopManager) colorSpaceLocked(name uintptr) uintptr {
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

const maxCachedLoopSprites = 32

func (m *loopManager) cgImageForSprite(key loopSpriteKey, src *image.RGBA, cs uintptr) uintptr {
	if m.spriteCache == nil {
		m.spriteCache = make(map[loopSpriteKey]loopSpriteEntry, 8)
	}
	if key.spriteID != 0 {
		if e, ok := m.spriteCache[key]; ok {
			m.spriteClock++
			e.used = m.spriteClock
			m.spriteCache[key] = e
			return e.img
		}
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	// Build premultiplied RGBA bytes multiplying src RGB+A by tint key.col.
	// White premultiplied alpha masks (sr==sg==sb==sa) tint identically to
	// alpha-only tinting, while multicolor RGBA sprites preserve their RGB.
	buf := make([]byte, w*h*4)
	cr := uint32(key.col.R)
	cg := uint32(key.col.G)
	cb := uint32(key.col.B)
	ca := uint32(key.col.A)
	for y := range h {
		srcRow := src.Pix[(b.Min.Y+y-src.Rect.Min.Y)*src.Stride:]
		dstRow := buf[y*w*4:]
		for x := range w {
			si := (b.Min.X + x - src.Rect.Min.X) * 4
			sa := uint32(srcRow[si+3])
			if sa == 0 || ca == 0 {
				continue
			}
			sr := uint32(srcRow[si+0])
			sg := uint32(srcRow[si+1])
			sb := uint32(srcRow[si+2])
			a := (sa*ca + 127) / 255
			di := x * 4
			dstRow[di+0] = byte((sr*cr*ca + 32512) / 65025)
			dstRow[di+1] = byte((sg*cg*ca + 32512) / 65025)
			dstRow[di+2] = byte((sb*cb*ca + 32512) / 65025)
			dstRow[di+3] = byte(a)
		}
	}
	cfData := cfDataCreate(0, &buf[0], len(buf))
	runtime.KeepAlive(buf)
	if cfData == 0 {
		return 0
	}
	prov := cgDataProviderCFData(cfData)
	cfReleaseFn(cfData)
	if prov == 0 {
		return 0
	}
	img := cgImageCreate(
		uintptr(w), uintptr(h), 8, 32, uintptr(w*4),
		cs,
		cgBitmapByteOrder32Big|cgImageAlphaPremultipliedLast,
		prov, 0, true, 0,
	)
	cgDataProviderRelease(prov)
	if img == 0 {
		return 0
	}
	if key.spriteID != 0 {
		if len(m.spriteCache) >= maxCachedLoopSprites {
			m.evictLRUSpriteLocked()
		}
		m.spriteClock++
		m.spriteCache[key] = loopSpriteEntry{img: img, used: m.spriteClock}
	}
	return img
}

// evictLRUSpriteLocked releases the least recently used cached sprite. A layer showing it keeps
// its own reference.
func (m *loopManager) evictLRUSpriteLocked() {
	var (
		oldest loopSpriteKey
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
	if img := m.spriteCache[oldest].img; img != 0 {
		cgImageRelease(img)
	}
	delete(m.spriteCache, oldest)
}

// applyLocked reconciles Core Animation sublayers onto hostLayer inside an
// active CATransaction (disableActions=true).
func (m *loopManager) applyLocked(hostLayer objc.ID, pxW, pxH int, colorSpace uintptr) {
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
			m.root.Send(sel_removeFromSuperlayer)
			m.root.Send(sel_release)
			m.root = 0
		}
		return
	}
	cs := m.colorSpaceLocked(colorSpace)

	// Determine coordinate mapping from physical pixels to hostLayer's points.
	bounds := objc.Send[cgRect](hostLayer, sel_bounds)
	scale := m.pending[0].NativeLoop.Scale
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

	if m.root == 0 {
		m.root = objc.ID(class_CALayer).Send(sel_layer)
		m.root.Send(sel_retain)
		m.root.Send(sel_setGeometryFlipped, true)
		m.root.Send(sel_setMasksToBounds, true)
		hostLayer.Send(sel_addSublayer, m.root)
	}
	m.root.Send(sel_setFrame, bounds)

	// Index existing slots by ID so scrolling/resizing reuses live layers and animations.
	byID := make(map[uint64]*loopSlot, len(m.slots))
	for _, s := range m.slots {
		if s.id != 0 {
			byID[s.id] = s
		}
	}
	nextSlots := make([]*loopSlot, 0, len(m.pending))
	used := make(map[*loopSlot]bool, len(m.pending))

	for i := range m.pending {
		pl := &m.pending[i]
		lp := &pl.NativeLoop
		if lp.Bounds.Empty() || lp.Period <= 0 {
			continue
		}
		var slot *loopSlot
		if lp.ID != 0 {
			if existing, ok := byID[lp.ID]; ok && !used[existing] {
				slot = existing
			}
		}
		if slot == nil && i < len(m.slots) && !used[m.slots[i]] && lp.ID == 0 {
			slot = m.slots[i]
		}
		if slot == nil {
			clipL := objc.ID(class_CALayer).Send(sel_layer)
			clipL.Send(sel_retain)
			contentL := objc.ID(class_CALayer).Send(sel_layer)
			contentL.Send(sel_retain)
			clipL.Send(sel_addSublayer, contentL)
			m.root.Send(sel_addSublayer, clipL)
			slot = &loopSlot{id: lp.ID, clipLayer: clipL, contentLayer: contentL}
		} else {
			slot.id = lp.ID
		}
		used[slot] = true
		nextSlots = append(nextSlots, slot)

		// Empty Clip with zero ClipRadius means clipped only to the surface
		// (m.root already masks to surface bounds), so NativeLoopHop and
		// rotated corners are never truncated to lp.Bounds.
		hasClip := !lp.Clip.Empty() || lp.ClipRadius > 0
		slot.clipLayer.Send(sel_setMasksToBounds, hasClip)
		var clipPx image.Rectangle
		var clipFrame cgRect
		if hasClip {
			clipPx = lp.Clip
			if clipPx.Empty() {
				clipPx = lp.Bounds
			}
			clipFrame = cgRect{
				Origin: cgPoint{X: float64(clipPx.Min.X) * sx, Y: float64(clipPx.Min.Y) * sy},
				Size:   cocoa.CGSize{Width: float64(clipPx.Dx()) * sx, Height: float64(clipPx.Dy()) * sy},
			}
		} else {
			clipFrame = bounds
		}
		slot.clipLayer.Send(sel_setFrame, clipFrame)
		slot.clipLayer.Send(sel_setCornerRadius, float64(lp.ClipRadius)*sx)

		contentFrame := cgRect{
			Origin: cgPoint{
				X: float64(lp.Bounds.Min.X-clipPx.Min.X) * sx,
				Y: float64(lp.Bounds.Min.Y-clipPx.Min.Y) * sy,
			},
			Size: cocoa.CGSize{
				Width:  float64(lp.Bounds.Dx()) * sx,
				Height: float64(lp.Bounds.Dy()) * sy,
			},
		}
		slot.contentLayer.Send(sel_setFrame, contentFrame)
		loopScale := lp.Scale
		if loopScale <= 0 {
			loopScale = scale
		}
		slot.contentLayer.Send(sel_setContentsScale, loopScale)

		// Update content only when visual identity changes.
		ck := loopContentKey{
			hasSprite:    lp.Sprite != nil,
			col:          lp.Color,
			cornerRadius: float64(lp.CornerRadius) * sx,
		}
		if lp.Sprite != nil {
			sb := lp.Sprite.Bounds()
			ck.sprite = loopSpriteKey{spriteID: lp.SpriteID, w: sb.Dx(), h: sb.Dy(), col: lp.Color}
			if lp.SpriteID == 0 {
				ck.spriteSum = pl.spriteSum
			}
		}
		if !slot.hasContent || slot.content != ck {
			if lp.Sprite != nil {
				img := m.cgImageForSprite(ck.sprite, lp.Sprite, cs)
				slot.contentLayer.Send(sel_setBackgroundColor, uintptr(0))
				slot.contentLayer.Send(sel_setCornerRadius, float64(0))
				slot.contentLayer.Send(sel_setContents, img)
				if ck.sprite.spriteID == 0 && img != 0 {
					cgImageRelease(img)
				}
			} else {
				slot.contentLayer.Send(sel_setContents, uintptr(0))
				comps := [4]float64{
					float64(lp.Color.R) / 255.0,
					float64(lp.Color.G) / 255.0,
					float64(lp.Color.B) / 255.0,
					float64(lp.Color.A) / 255.0,
				}
				col := cgColorCreate(cs, &comps[0])
				runtime.KeepAlive(comps)
				slot.contentLayer.Send(sel_setBackgroundColor, col)
				if col != 0 {
					cgColorRelease(col)
				}
				slot.contentLayer.Send(sel_setCornerRadius, ck.cornerRadius)
			}
			slot.content = ck
			slot.hasContent = true
		}

		// Attach or update CAAnimation only when motion parameters change.
		ak := loopAnimKey{
			kind:       lp.Kind,
			period:     lp.Period,
			minOpacity: lp.MinOpacity,
			hopPt:      float64(lp.HopPx) * sy,
		}
		if !slot.hasAnim || slot.anim != ak {
			anim := buildLoopAnimation(lp, ak)
			if anim != 0 {
				slot.contentLayer.Send(sel_addAnimationForKey, anim, nsKeyLoopAnim)
			}
			slot.anim = ak
			slot.hasAnim = true
		}
	}

	// Tear down any slots no longer present.
	for _, s := range m.slots {
		if !used[s] {
			s.destroy()
		}
	}
	m.slots = nextSlots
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

func buildLoopAnimation(lp *graphicsdriver.NativeLoop, ak loopAnimKey) objc.ID {
	dur := lp.Period.Seconds()
	if dur <= 0 {
		return 0
	}
	phase := lp.Phase.Seconds()
	if phase < 0 {
		phase = 0
	}
	beginTime := caCurrentMediaTime() - phase

	var anim objc.ID
	switch lp.Kind {
	case graphicsdriver.NativeLoopRotate:
		anim = objc.ID(class_CABasicAnimation).Send(sel_animationWithKeyPath, nsKeyRotZ)
		anim.Send(sel_setFromValue, nsNumber(0))
		anim.Send(sel_setToValue, nsNumber(2*math.Pi))
	case graphicsdriver.NativeLoopPulse:
		lo := float64(lp.MinOpacity)
		if lo < 0 {
			lo = 0
		}
		if lo > 1 {
			lo = 1
		}
		anim = objc.ID(class_CAKeyframeAnimation).Send(sel_animationWithKeyPath, nsKeyOpacity)
		anim.Send(sel_setValues, nsArray(nsNumber(1.0), nsNumber(lo), nsNumber(1.0)))
		anim.Send(sel_setKeyTimes, nsArray(nsNumber(0.0), nsNumber(0.5), nsNumber(1.0)))
		tf := objc.ID(class_CAMediaTimingFunction).Send(sel_functionWithName, nsTimingEaseInOut)
		anim.Send(sel_setTimingFunctions, nsArray(tf, tf))
	case graphicsdriver.NativeLoopHop:
		anim = objc.ID(class_CAKeyframeAnimation).Send(sel_animationWithKeyPath, nsKeyTransY)
		anim.Send(sel_setValues, nsArray(nsNumber(0.0), nsNumber(ak.hopPt), nsNumber(0.0)))
		anim.Send(sel_setKeyTimes, nsArray(nsNumber(0.0), nsNumber(0.5), nsNumber(1.0)))
		tf := objc.ID(class_CAMediaTimingFunction).Send(sel_functionWithName, nsTimingEaseInOut)
		anim.Send(sel_setTimingFunctions, nsArray(tf, tf))
	default:
		return 0
	}
	anim.Send(sel_setDuration, dur)
	anim.Send(sel_setBeginTime, beginTime)
	anim.Send(sel_setRepeatCount, float32(math.MaxFloat32))
	anim.Send(sel_setRemovedOnCompletion, false)
	return anim
}
