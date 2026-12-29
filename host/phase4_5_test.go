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

package host_test

import (
	"errors"
	"image"
	"image/color"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
)

// Compile-time assertions freezing the exact exported Phase 4 & Phase 5 Go API signatures.
var (
	_ func(*host.Surface) uintptr                                                = (*host.Surface).DCompDevice
	_ func(*host.Surface) (uintptr, error)                                       = (*host.Surface).CreateUnderlayVisual
	_ func(*host.Surface, uintptr, image.Rectangle, image.Rectangle, bool) error = (*host.Surface).SetUnderlayVisualBounds
	_ func(*host.Surface, uintptr, color.Color) error                            = (*host.Surface).SetUnderlayVisualBackground
	_ func(*host.Surface, uintptr)                                               = (*host.Surface).RemoveUnderlayVisual
	_ func(*host.Surface) error                                                  = (*host.Surface).CommitDComp

	_ func() host.VulkanDRMInfo                          = host.QueryVulkanDRMInfo
	_ func() (int, error)                                = host.PollReleases
	_ func(ggfx.DMABufDesc, func()) (*ggfx.Image, error) = ggfx.NewExternalDMABufImage
)

func TestFrozenAPITypesAndSafeDefaults(t *testing.T) {
	// Verify frozen struct field names and types.
	var drm host.VulkanDRMInfo
	_ = drm.Available
	_ = drm.RenderNode
	_ = drm.RenderMajor
	_ = drm.RenderMinor
	_ = drm.Formats
	_ = drm.Modifiers

	desc := ggfx.DMABufDesc{
		Width:      64,
		Height:     64,
		FourCC:     'A' | ('R' << 8) | ('2' << 16) | ('4' << 24),
		SyncFileFD: -1,
		Planes: []ggfx.DMABufPlane{
			{FD: 3, Stride: 256, Offset: 0, Modifier: 0},
		},
	}

	// Nil *host.Surface DComp methods degrade safely.
	var nilSurf *host.Surface
	if got := nilSurf.DCompDevice(); got != 0 {
		t.Fatalf("nil Surface.DCompDevice() = %#x, want 0", got)
	}
	if _, err := nilSurf.CreateUnderlayVisual(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("nil Surface.CreateUnderlayVisual() = %v, want ErrUnsupported", err)
	}
	if err := nilSurf.SetUnderlayVisualBounds(1, image.Rect(0, 0, 10, 10), image.Rect(0, 0, 10, 10), true); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("nil Surface.SetUnderlayVisualBounds() = %v, want ErrUnsupported", err)
	}
	if err := nilSurf.SetUnderlayVisualBackground(1, color.Black); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("nil Surface.SetUnderlayVisualBackground(color) = %v, want ErrUnsupported", err)
	}
	if err := nilSurf.SetUnderlayVisualBackground(1, nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("nil Surface.SetUnderlayVisualBackground(nil) = %v, want ErrUnsupported", err)
	}
	nilSurf.RemoveUnderlayVisual(1)
	if err := nilSurf.CommitDComp(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("nil Surface.CommitDComp() = %v, want ErrUnsupported", err)
	}

	// Invalid DMABufDesc is rejected cleanly even before Init.
	if _, err := ggfx.NewExternalDMABufImage(ggfx.DMABufDesc{}, nil); err == nil {
		t.Fatal("NewExternalDMABufImage(empty) = nil, want error")
	}

	// Calling with a valid descriptor before Init (or on non-Vulkan driver) returns an error
	// without invoking onRelease.
	releaseCalled := false
	if img, err := ggfx.NewExternalDMABufImage(desc, func() { releaseCalled = true }); err == nil || img != nil {
		t.Fatalf("NewExternalDMABufImage on non-Vulkan/uninitialized driver = (%v, %v), want error", img, err)
	}
	if releaseCalled {
		t.Fatal("onRelease must not be called when NewExternalDMABufImage fails")
	}
}
