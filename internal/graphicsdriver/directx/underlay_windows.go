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

package directx

import (
	"errors"
	"image"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// dcompTree is the DirectComposition visual tree of a window without a redirection surface:
//
//	target
//	└── root
//	    ├── underlays[0..N]  native child views, such as WebView2, below the swap chain
//	    └── content          the swap chain
//
// The tree is made with the surface, before its first screen image, so that a host can attach
// underlay visuals as soon as the surface exists. The swap chain fills content once its first frame
// is presented, and again whenever it is created anew for a different alpha mode (see
// swapChain.commitComposition).
//
// The rendering thread sets content and commits after a present, while the host adds, moves, and
// removes underlays and commits from its own thread, so mu guards every call into the tree.
type dcompTree struct {
	mu        sync.Mutex
	device    *_IDCompositionDevice
	target    *_IDCompositionTarget
	root      *_IDCompositionVisual
	content   *_IDCompositionVisual
	underlays []*_IDCompositionVisual

	// transparent is the alpha mode the host asked for with SetOpaque: false (the default) presents
	// the swap chain opaque, ignoring its alpha, and true premultiplied, so the underlays show where
	// the screen is transparent. The swap chain picks it up at the next draw to its screen.
	transparent atomic.Bool
}

func newDCompTree(window windows.HWND) (_ *dcompTree, ferr error) {
	t := &dcompTree{}
	defer func() {
		if ferr != nil {
			t.release()
		}
	}()

	// Each window has its own DirectComposition device, as the device commits the visual tree
	// independently of the other windows.
	device, err := _DCompositionCreateDevice(nil)
	if err != nil {
		return nil, err
	}
	t.device = device

	target, err := device.CreateTargetForHwnd(window, true)
	if err != nil {
		return nil, err
	}
	t.target = target

	root, err := device.CreateVisual()
	if err != nil {
		return nil, err
	}
	t.root = root

	content, err := device.CreateVisual()
	if err != nil {
		return nil, err
	}
	t.content = content

	if err := root.AddVisual(content, false, nil); err != nil {
		return nil, err
	}
	if err := target.SetRoot(root); err != nil {
		return nil, err
	}
	if err := device.Commit(); err != nil {
		return nil, err
	}
	return t, nil
}

// release removes the underlays the host left and releases the whole tree.
func (t *dcompTree) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, v := range t.underlays {
		if t.root != nil {
			_ = t.root.RemoveVisual(v)
		}
		v.Release()
	}
	t.underlays = nil
	if t.content != nil {
		t.content.Release()
		t.content = nil
	}
	if t.root != nil {
		t.root.Release()
		t.root = nil
	}
	if t.target != nil {
		t.target.Release()
		t.target = nil
	}
	if t.device != nil {
		t.device.Release()
		t.device = nil
	}
}

// setSwapChain shows swapChain in the content visual, instead of previous, and commits. previous is
// nil if the visual shows nothing yet. If the commit fails, the visual keeps previous, so that a
// later commit, such as the host's, does not show swapChain, which the caller might release.
func (t *dcompTree) setSwapChain(swapChain, previous *_IDXGISwapChain) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	if err := t.content.SetContent(unsafe.Pointer(swapChain)); err != nil {
		return err
	}
	if err := t.device.Commit(); err != nil {
		return errors.Join(err, t.content.SetContent(unsafe.Pointer(previous)))
	}
	return nil
}

func (t *dcompTree) commit() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	return t.device.Commit()
}

func (t *dcompTree) findUnderlay(visual uintptr) int {
	return slices.IndexFunc(t.underlays, func(v *_IDCompositionVisual) bool {
		return uintptr(unsafe.Pointer(v)) == visual
	})
}

// compositionHost gives a surface presented through a dcompTree the underlay capabilities
// (graphicsdriver.UnderlaySurface and graphicsdriver.DCompSurface). On a surface bound directly to
// its window, tree is nil and the capabilities report unsupported.
type compositionHost struct {
	tree *dcompTree
}

var errNoDComp = errors.New("directx: the surface is not presented through DirectComposition")

// SupportsUnderlay implements graphicsdriver.UnderlaySurface.
func (h *compositionHost) SupportsUnderlay() bool {
	if h.tree == nil {
		return false
	}
	h.tree.mu.Lock()
	defer h.tree.mu.Unlock()
	return h.tree.device != nil
}

// SetOpaque implements graphicsdriver.UnderlaySurface. It applies from the next draw to the
// surface's screen, which creates the swap chain anew in the other alpha mode.
func (h *compositionHost) SetOpaque(opaque bool) {
	if h.tree != nil {
		h.tree.transparent.Store(!opaque)
	}
}

// SyncNextPresent implements graphicsdriver.UnderlaySurface. Presenting and committing the
// DirectComposition tree are separate transactions, so it is never supported.
func (h *compositionHost) SyncNextPresent(fn func()) bool {
	return false
}

// DCompDevice implements graphicsdriver.DCompSurface.
func (h *compositionHost) DCompDevice() uintptr {
	if h.tree == nil {
		return 0
	}
	h.tree.mu.Lock()
	defer h.tree.mu.Unlock()
	return uintptr(unsafe.Pointer(h.tree.device))
}

// CreateUnderlayVisual implements graphicsdriver.DCompSurface. The visual goes right below the swap
// chain, above the underlays created before it. It shows nothing until SetUnderlayVisualBounds
// places it, and the host commits.
func (h *compositionHost) CreateUnderlayVisual() (uintptr, error) {
	if h.tree == nil {
		return 0, errNoDComp
	}
	t := h.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return 0, errNoDComp
	}
	v, err := t.device.CreateVisual()
	if err != nil {
		return 0, err
	}
	if err := t.root.AddVisual(v, false, t.content); err != nil {
		v.Release()
		return 0, err
	}
	t.underlays = append(t.underlays, v)
	return uintptr(unsafe.Pointer(v)), nil
}

// SetUnderlayVisualBounds implements graphicsdriver.DCompSurface. bounds is where the visual's
// origin and size go in the window, in pixels; clip, when not empty, is the part of the window it
// shows in. The change shows with the host's next commit.
func (h *compositionHost) SetUnderlayVisualBounds(visual uintptr, bounds, clip image.Rectangle, visible bool) error {
	if h.tree == nil {
		return errNoDComp
	}
	t := h.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return errNoDComp
	}
	i := t.findUnderlay(visual)
	if i < 0 {
		return errors.New("directx: unknown DirectComposition underlay visual")
	}
	v := t.underlays[i]
	if err := v.SetTranslation(float32(bounds.Min.X), float32(bounds.Min.Y)); err != nil {
		return err
	}
	r := underlayLocalClip(bounds, clip, visible)
	return v.SetClipRect(&r)
}

// RemoveUnderlayVisual implements graphicsdriver.DCompSurface. The visual disappears with the host's
// next commit.
func (h *compositionHost) RemoveUnderlayVisual(visual uintptr) {
	if h.tree == nil || visual == 0 {
		return
	}
	t := h.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	i := t.findUnderlay(visual)
	if i < 0 {
		return
	}
	v := t.underlays[i]
	t.underlays = slices.Delete(t.underlays, i, i+1)
	if t.root != nil {
		_ = t.root.RemoveVisual(v)
	}
	v.Release()
}

// CommitDComp implements graphicsdriver.DCompSurface.
func (h *compositionHost) CommitDComp() error {
	if h.tree == nil {
		return errNoDComp
	}
	return h.tree.commit()
}

// underlayLocalClip returns the clip rectangle, in the underlay visual's own coordinates, that shows
// the part of bounds inside clip, or all of bounds when clip is empty. A hidden visual or one
// outside clip gets an empty rectangle.
func underlayLocalClip(bounds, clip image.Rectangle, visible bool) _D2D_RECT_F {
	if !visible || bounds.Empty() {
		return _D2D_RECT_F{}
	}
	if !clip.Empty() {
		clip = clip.Intersect(bounds)
		if clip.Empty() {
			return _D2D_RECT_F{}
		}
	} else {
		clip = bounds
	}
	r := clip.Sub(bounds.Min)
	f := func(v int) float32 { return float32(min(max(v, math.MinInt32), math.MaxInt32)) }
	return _D2D_RECT_F{Left: f(r.Min.X), Top: f(r.Min.Y), Right: f(r.Max.X), Bottom: f(r.Max.Y)}
}

var (
	_ graphicsdriver.UnderlaySurface = (*compositionHost)(nil)
	_ graphicsdriver.DCompSurface    = (*compositionHost)(nil)
)
