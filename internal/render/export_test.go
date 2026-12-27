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

package render

import (
	"errors"
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

const (
	MaxPixelsCacheSize = maxPixelsCacheSize
	DividedTileSize    = dividedTileSize
)

// CachedPixelsSizeForTesting returns the total size in bytes of the cached tiles.
func (i *Image) CachedPixelsSizeForTesting() int {
	var size int
	for _, t := range i.cache.tiles {
		size += len(t.pixels)
	}
	return size
}

// ReadPixelsForTesting reads the pixels of region.
func (i *Image) ReadPixelsForTesting(pixels []byte, region image.Rectangle) (bool, error) {
	lifecycleM.RLock()
	defer lifecycleM.RUnlock()
	err := i.readPixels(pixels, region)
	return err == nil, err
}

// swapDriverForTesting replaces the active driver under lifecycleM and returns the previous one.
func swapDriverForTesting(g graphicsdriver.Graphics) graphicsdriver.Graphics {
	lifecycleM.Lock()
	prev := driver
	storeDriverLocked(g)
	lifecycleM.Unlock()
	return prev
}

// LoseFrameForTesting ends the open frame with a flush that fails before any of its commands runs,
// and begins the next one.
func LoseFrameForTesting(t testing.TB) {
	t.Helper()
	if err := EndFrame(); err != nil {
		t.Fatal(err)
	}

	beginErr := errors.New("injected Begin failure")
	lifecycleM.Lock()
	realDriver := driver
	d := &importerDriver{Graphics: realDriver}
	d.beginErr.Store(&beginErr)
	storeDriverLocked(d)
	lifecycleM.Unlock()

	err := errors.Join(Flush(false), DrainDisposals())

	lifecycleM.Lock()
	storeDriverLocked(realDriver)
	lifecycleM.Unlock()
	theErr.Store(nil)
	if err := BeginFrame(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, beginErr) {
		t.Fatalf("the lost frame's error is %v, want %v", err, beginErr)
	}
}

// NextFrameForTesting ends the open frame and begins the next one.
func NextFrameForTesting(t testing.TB) {
	t.Helper()
	err := errors.Join(EndFrame(), Flush(false))
	if beginErr := BeginFrame(); beginErr != nil {
		// It returns the error of a read in the last frame, and only once.
		err = errors.Join(err, beginErr, BeginFrame())
	}
	if err != nil {
		t.Error(err)
	}
}
