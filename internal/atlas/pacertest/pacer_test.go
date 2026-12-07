// Copyright 2026 The Ebitengine Authors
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

// Package pacertest_test flushes to a driver of its own, so it has a process to itself: the other
// tests of the renderer run in a frame of the real driver.
package pacertest_test

import (
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

type noopImage struct {
	graphicsdriver.Image
}

func (noopImage) Dispose() {}

type frameDriver struct {
	graphicsdriver.Graphics
	images   int
	frames   int
	presents int
}

func (*frameDriver) Close() error {
	return nil
}

func (*frameDriver) Trim() error {
	return nil
}

func (*frameDriver) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            4096,
		ClipSpaceDepthZeroToOne: true,
		SupportsA8:              true,
		Supports3D:              true,
	}
}

func (*frameDriver) Begin() error {
	return nil
}

func (g *frameDriver) NewImage(int, int, graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	g.images++
	return noopImage{}, nil
}

func (g *frameDriver) End(mode graphicsdriver.FlushMode) error {
	if mode != graphicsdriver.FlushModeIntermediate {
		g.frames++
	}
	if mode == graphicsdriver.FlushModePresent {
		g.presents++
	}
	return nil
}

func TestSkippedPresentationFlushesCommands(t *testing.T) {
	var driver frameDriver
	const frames = 10
	for frame := range frames {
		graphicscommand.NewImage(1, 1, nil, "")
		if err := atlas.FlushCommands(&driver, false); err != nil {
			t.Fatal(err)
		}
		if driver.images != frame+1 || driver.frames != frame+1 || driver.presents != 0 {
			t.Errorf("frame %d without presentation: images = %d, frames = %d, presents = %d; want %d, %d, 0", frame, driver.images, driver.frames, driver.presents, frame+1, frame+1)
		}
	}
	graphicscommand.NewImage(1, 1, nil, "")
	if err := atlas.FlushCommands(&driver, true); err != nil {
		t.Fatal(err)
	}
	if driver.images != frames+1 || driver.frames != frames+1 || driver.presents != 1 {
		t.Errorf("after presentation resumes: images = %d, frames = %d, presents = %d; want %d, %d, 1", driver.images, driver.frames, driver.presents, frames+1, frames+1)
	}
}
