// Copyright 2014 Hajime Hoshi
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

package ggfx

import (
	"image"
	"sync"
	"weak"

	"github.com/ironpark/ggfx/internal/pool"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/render"
)

// subImageSweepInterval is how many ticks apart subImageCache is swept on cache misses and
// during Flush/Trim frame sweeps, matching render's mipmap/pixel-cache sweep intervals.
const subImageSweepInterval = recent.Window / 4

// subImageCacheRegistry tracks original images with a non-empty subImageCache using weak pointers
// so idle caches are reclaimed on Flush/Trim without keeping otherwise-unreachable images alive.
//
// Lock ordering invariant:
//
//	img.subImageCacheM -> subImageCacheRegistry.mu
//
// mu is strictly a leaf lock: img.subImageCacheM is never acquired while mu is held.
type subImageCacheRegistry struct {
	mu        sync.Mutex
	entries   map[weak.Pointer[Image]]struct{}
	lastSweep int64
}

func (r *subImageCacheRegistry) add(img *Image) {
	p := weak.Make(img)
	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[weak.Pointer[Image]]struct{}{}
	}
	r.entries[p] = struct{}{}
	r.mu.Unlock()
}

func (r *subImageCacheRegistry) remove(p weak.Pointer[Image]) {
	r.mu.Lock()
	delete(r.entries, p)
	if len(r.entries) == 0 {
		r.entries = nil
	}
	r.mu.Unlock()
}

func (r *subImageCacheRegistry) removeValue(img *Image) {
	r.remove(weak.Make(img))
}

func (r *subImageCacheRegistry) sweep(now, interval int64, visit func(img *Image, p weak.Pointer[Image])) {
	r.mu.Lock()
	if (interval > 0 && now-r.lastSweep < interval) || len(r.entries) == 0 {
		r.mu.Unlock()
		return
	}
	if now > r.lastSweep {
		r.lastSweep = now
	}
	snapshot := make([]weak.Pointer[Image], 0, len(r.entries))
	for p := range r.entries {
		snapshot = append(snapshot, p)
	}
	r.mu.Unlock()

	var dead []weak.Pointer[Image]
	for _, p := range snapshot {
		img := p.Value()
		if img == nil {
			dead = append(dead, p)
			continue
		}
		visit(img, p)
	}

	if len(dead) > 0 {
		r.mu.Lock()
		for _, p := range dead {
			delete(r.entries, p)
		}
		if len(r.entries) == 0 {
			r.entries = nil
		}
		r.mu.Unlock()
	}
}

var theSubImageCacheRegistry subImageCacheRegistry

func init() {
	render.AddFrameSweeper(sweepSubImageCaches)
}

func sweepSubImageCaches(now int64) {
	theSubImageCacheRegistry.sweep(now, subImageSweepInterval, func(img *Image, p weak.Pointer[Image]) {
		img.subImageCacheM.Lock()
		if len(img.subImageCache) > 0 {
			img.sweepSubImageCacheLocked(now)
		}
		if len(img.subImageCache) == 0 && img.inSubImageCacheRegistry {
			img.inSubImageCacheRegistry = false
			theSubImageCacheRegistry.remove(p)
		}
		img.subImageCacheM.Unlock()
	})
}

// sweepSubImageCacheLocked evicts sub-image cache entries unused for more than recent.Window ticks
// and nils the map when empty to release its buckets. Caller must hold i.subImageCacheM.
func (i *Image) sweepSubImageCacheLocked(now int64) {
	i.subImageGCLastTick = now
	for r, img := range i.subImageCache {
		if now-img.atime.Load() > recent.Window {
			delete(i.subImageCache, r)
		}
	}
	if len(i.subImageCache) == 0 {
		i.subImageCache = nil
	}
}

func (i *Image) clearSubImageCache() {
	i.subImageCacheM.Lock()
	i.clearSubImageCacheLocked()
	i.subImageCacheM.Unlock()
}

// clearSubImageCacheLocked releases i.subImageCache and unregisters i from the frame sweeper.
// Caller must hold i.subImageCacheM.
func (i *Image) clearSubImageCacheLocked() {
	i.subImageCache = nil
	i.subImageGCLastTick = 0
	if i.inSubImageCacheRegistry {
		i.inSubImageCacheRegistry = false
		theSubImageCacheRegistry.removeValue(i)
	}
}

// theImagePool is a global pool of Image structs to reduce allocations.
// [Image.RecyclableSubImage] draws from this pool; [Image.Recycle] returns to it.
var theImagePool = pool.Pool[*Image]{
	New: func() *Image { return &Image{} },
}

// SubImage returns an image representing the portion of the image p visible through r.
// The returned value shares pixels with the original image.
//
// The returned value is always *Image.
//
// If the image is disposed, SubImage returns nil.
//
// A sub-image returned by SubImage can be used as a rendering source and a rendering destination.
// If a sub-image is used as a rendering source, the image is used as if it is a small image.
// If a sub-image is used as a rendering destination, the region being rendered is clipped.
//
// Successive uses of multiple various regions as rendering destination is still efficient
// when all the underlying images are the same, but some platforms like browsers might not work efficiently.
//
// A sub-image is valid until [Image.SetOrigin] moves its original image's origin: any later use
// of it panics.
func (i *Image) SubImage(r image.Rectangle) image.Image {
	i.copyCheck()
	if i.isDisposed() {
		return nil
	}

	if i.isSubImage() {
		return i.original.SubImage(r.Intersect(i.Bounds()))
	}

	i.subImageCacheM.Lock()
	defer i.subImageCacheM.Unlock()

	// The image might already be disposed in another goroutine.
	// Recheck this.
	if i.isDisposed() {
		return nil
	}

	// The region and the origin generation the sub-image is stamped with are of one snapshot,
	// taken under subImageCacheM as SetOrigin replaces it, so that the cache holds sub-images of
	// the current generation alone.
	g := i.geom.Load()
	r = r.Intersect(g.bounds)
	// Need to check Empty explicitly. See the standard image package implementations.
	if r.Empty() {
		r = image.Rectangle{}
	}

	if img, ok := i.subImageCache[r]; ok {
		img.updateAccessTime()
		return img
	}

	tick := render.Tick()
	if len(i.subImageCache) > 0 && tick-i.subImageGCLastTick >= subImageSweepInterval {
		i.sweepSubImageCacheLocked(tick)
	}

	img := &Image{}
	img.image = i.image
	img.bounds = r
	img.originGeom = g
	img.original = i
	img.addr = img

	if i.subImageCache == nil {
		i.subImageCache = map[image.Rectangle]*Image{}
		i.subImageGCLastTick = tick
		if !i.inSubImageCacheRegistry {
			i.inSubImageCacheRegistry = true
			theSubImageCacheRegistry.add(i)
		}
	}
	i.subImageCache[r] = img
	img.atime.Store(tick)

	return img
}

// RecyclableSubImage returns a sub-image of the image from a global pool.
// The returned sub-image can be returned to the pool by calling [Image.Recycle].
//
// RecyclableSubImage is useful when you need to create many sub-images with different bounds,
// and want to avoid repeated allocations.
//
// Unlike [Image.SubImage], the returned sub-image is not cached internally.
// The caller is responsible for managing the lifecycle of the returned image.
//
// If the image is disposed, RecyclableSubImage panics. Like one of [Image.SubImage], the returned
// sub-image is valid until [Image.SetOrigin] moves its original image's origin, but it can still
// be recycled then.
func (i *Image) RecyclableSubImage(r image.Rectangle) *Image {
	i.copyCheck()
	if i.isDisposed() {
		panic("ggfx: the image is already disposed")
	}

	if i.isSubImage() {
		return i.original.RecyclableSubImage(r.Intersect(i.Bounds()))
	}

	g := i.geom.Load()
	r = r.Intersect(g.bounds)
	// Need to check Empty explicitly. See the standard image package implementations.
	if r.Empty() {
		r = image.Rectangle{}
	}

	img := theImagePool.Get()
	img.image = i.image
	img.bounds = r
	img.originGeom = g
	img.original = i
	img.addr = img
	img.recyclable = true

	return img
}

// Recycle puts the Image struct back into a global pool for reuse, reducing allocations.
// After Recycle is called, the image must not be used; the behavior is undefined.
//
// Recycle can only be called on images created by [Image.RecyclableSubImage].
// Calling Recycle on any other image causes a panic.
func (i *Image) Recycle() {
	i.copyCheck()
	if !i.recyclable {
		panic("ggfx: Recycle can only be called on an image created by RecyclableSubImage")
	}

	// Clear all fields to release references and reset state.
	i.addr = nil
	i.image = nil
	i.original = nil
	i.bounds = image.Rectangle{}
	i.originGeom = nil
	i.subImageCache = nil
	i.subImageGCLastTick = 0
	i.inSubImageCacheRegistry = false
	i.atime.Store(0)
	i.pending = nil
	i.hasPending.Store(false)
	i.recyclable = false

	theImagePool.Put(i)
}
