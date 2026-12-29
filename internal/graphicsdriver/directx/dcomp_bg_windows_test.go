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
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// fakeUnderlays is the host's side of a fake DirectComposition tree: its root, whose children it keeps
// in their order, and the visuals that the fake device creates, named v0, v1 and so on in the order of
// their creation. The calls into them are events of the fakeComposition, next to its commits.
type fakeUnderlays struct {
	*fakeComposition

	tree    *dcompTree
	root    *_IDCompositionVisual
	content *_IDCompositionVisual
	visuals []*_IDCompositionVisual

	// children are the root's, from the bottom to the top.
	children []uintptr

	// failOnce makes the next call whose event starts with a key fail with the key's HRESULT.
	failOnce map[string]uintptr

	// keepAlive holds what a callback only has the address of.
	keepAlive []any

	painter *fakeBgPainter
}

var (
	theFakeUnderlays    *fakeUnderlays
	fakeUnderlaysOnce   sync.Once
	fakeDCompVisualVtbl _IDCompositionVisual_Vtbl
)

// call records a call into the fake tree and returns its HRESULT.
func (u *fakeUnderlays) call(event string) uintptr {
	u.events = append(u.events, event)
	for key, hr := range u.failOnce {
		if strings.HasPrefix(event, key) {
			delete(u.failOnce, key)
			return hr
		}
	}
	return 0
}

func (u *fakeUnderlays) visualName(v uintptr) string {
	switch v {
	case 0:
		return "nil"
	case uintptr(unsafe.Pointer(u.root)):
		return "root"
	case uintptr(unsafe.Pointer(u.content)):
		return "content"
	}
	i := slices.IndexFunc(u.visuals, func(c *_IDCompositionVisual) bool { return uintptr(unsafe.Pointer(c)) == v })
	return "v" + strconv.Itoa(i)
}

// order returns the root's children from the bottom to the top.
func (u *fakeUnderlays) order() []string {
	names := make([]string, len(u.children))
	for i, c := range u.children {
		names[i] = u.visualName(c)
	}
	return names
}

// released returns how often the swap chain sc<i> was released.
func (u *fakeUnderlays) released(i int) int {
	return u.releases[uintptr(unsafe.Pointer(u.chains[i]))]
}

func (u *fakeUnderlays) checkOrder(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := u.order(); !slices.Equal(got, want) {
		t.Errorf("%s: the root's children are %q from the bottom, want %q", what, got, want)
	}
}

// checkReleased checks how often each of the swap chains from sc1 on was released.
func (u *fakeUnderlays) checkReleased(t *testing.T, what string, want ...int) {
	t.Helper()
	for i, w := range want {
		if got := u.released(i + 1); got != w {
			t.Errorf("%s: sc%d was released %d times, want %d", what, i+1, got, w)
		}
	}
}

func initFakeUnderlayVtbls() {
	u := func() *fakeUnderlays { return theFakeUnderlays }

	fakeDCompDeviceVtbl.CreateVisual = syscall.NewCallback(func(this uintptr, out **_IDCompositionVisual) uintptr {
		// out is on the caller's stack, which moves if it grows. The result is written before anything
		// else that needs stack, and taken back if the call is to fail.
		v := &_IDCompositionVisual{vtbl: &fakeDCompVisualVtbl}
		*out = v
		n := len(u().visuals)
		u().visuals = append(u().visuals, v)
		if hr := u().call("create v" + strconv.Itoa(n)); hr != 0 {
			u().visuals = u().visuals[:n]
			u().keepAlive = append(u().keepAlive, v)
			return hr
		}
		return 0
	})
	fakeDCompDeviceVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		if u() != nil {
			u().call("device.release")
		}
		return 0
	})
	fakeDCompContentVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		if u() != nil {
			u().call("content.release")
		}
		return 0
	})

	fakeDCompVisualVtbl.Release = syscall.NewCallback(func(this uintptr) uintptr {
		u().call(u().visualName(this) + ".release")
		return 0
	})
	fakeDCompVisualVtbl.SetTransform = syscall.NewCallback(func(this uintptr, p *_D2D_MATRIX_3X2_F) uintptr {
		m := *p // On the caller's stack, like out above.
		return u().call(fmt.Sprintf("%s.transform %v", u().visualName(this), []float32{m.M11, m.M12, m.M21, m.M22, m.M31, m.M32}))
	})
	fakeDCompVisualVtbl.SetBitmapInterpolationMode = syscall.NewCallback(func(this, mode uintptr) uintptr {
		return u().call(fmt.Sprintf("%s.interpolation %d", u().visualName(this), mode))
	})
	fakeDCompVisualVtbl.SetBorderMode = syscall.NewCallback(func(this, mode uintptr) uintptr {
		return u().call(fmt.Sprintf("%s.border %d", u().visualName(this), mode))
	})
	fakeDCompVisualVtbl.SetClip_Object = syscall.NewCallback(func(this, clip uintptr) uintptr {
		if clip != 0 {
			return u().call(u().visualName(this) + ".clip object")
		}
		return u().call(u().visualName(this) + ".clip none")
	})
	fakeDCompVisualVtbl.SetClip = syscall.NewCallback(func(this uintptr, p *_D2D_RECT_F) uintptr {
		r := *p
		return u().call(fmt.Sprintf("%s.clip %v", u().visualName(this), []float32{r.Left, r.Top, r.Right, r.Bottom}))
	})
	fakeDCompVisualVtbl.SetContent = syscall.NewCallback(func(this, content uintptr) uintptr {
		return u().call(u().visualName(this) + ".content " + u().name(content))
	})
	fakeDCompVisualVtbl.AddVisual = syscall.NewCallback(func(this, visual, above, reference uintptr) uintptr {
		where := "below"
		if above != 0 {
			where = "above"
		}
		if hr := u().call(fmt.Sprintf("add %s %s %s", u().visualName(visual), where, u().visualName(reference))); hr != 0 {
			return hr
		}
		if this != uintptr(unsafe.Pointer(u().root)) {
			return 0
		}
		// Without a reference, below all the children is on top of them, as dcompTree puts it.
		i := len(u().children)
		if reference != 0 {
			i = slices.Index(u().children, reference)
			if above != 0 {
				i++
			}
		}
		u().children = slices.Insert(u().children, i, visual)
		return 0
	})
	fakeDCompVisualVtbl.RemoveVisual = syscall.NewCallback(func(this, visual uintptr) uintptr {
		if hr := u().call("remove " + u().visualName(visual)); hr != 0 {
			return hr
		}
		if this == uintptr(unsafe.Pointer(u().root)) {
			u().children = slices.DeleteFunc(u().children, func(c uintptr) bool { return c == visual })
		}
		return 0
	})
}

// fakeBgPainter is a dcompSolidPainter that makes fake swap chains, named like those of the
// fakeComposition.
type fakeBgPainter struct {
	t *testing.T
	u *fakeUnderlays

	closed atomic.Bool

	// err, if not nil, is what the next paintings fail with, and occluded what they report.
	err      error
	occluded bool

	// during, if not nil, runs while a painting is in progress.
	during func()

	painted [][3]uint8
}

func (p *fakeBgPainter) createPaintedSwapChain(r, g, b uint8) (*_IDXGISwapChain, bool, error) {
	if p.closed.Load() {
		return nil, false, errDCompPainterClosed
	}
	// Painting takes as long as the GPU does, so the tree must stay free for the rendering thread.
	if !p.u.tree.mu.TryLock() {
		p.t.Error("the tree's lock is held while a background is painted")
	} else {
		p.u.tree.mu.Unlock()
	}
	if p.err != nil {
		return nil, false, p.err
	}
	sc := p.u.newSwapChain()
	p.painted = append(p.painted, [3]uint8{r, g, b})
	p.u.events = append(p.u.events, fmt.Sprintf("paint %s #%02x%02x%02x", p.u.name(uintptr(unsafe.Pointer(sc))), r, g, b))
	if p.during != nil {
		p.during()
	}
	return sc, p.occluded, nil
}

func (p *fakeBgPainter) isClosed() bool { return p.closed.Load() }

func (p *fakeBgPainter) close() { p.closed.Store(true) }

// newFakeUnderlays returns the host's side of a fake DirectComposition tree, whose swap chain is sc0, and
// the fakes behind it.
func newFakeUnderlays(t *testing.T) (*compositionHost, *fakeUnderlays) {
	t.Helper()
	s, f := newFakeCompositionSwapChain(t)
	return newFakeUnderlaysFor(t, s, f)
}

// newFakeUnderlaysFor is newFakeUnderlays for the tree of s.
func newFakeUnderlaysFor(t *testing.T, s *swapChain, f *fakeComposition) (*compositionHost, *fakeUnderlays) {
	t.Helper()
	fakeUnderlaysOnce.Do(initFakeUnderlayVtbls)
	ensureFakeCOMStack()

	u := &fakeUnderlays{
		fakeComposition: f,
		tree:            s.tree,
		root:            &_IDCompositionVisual{vtbl: &fakeDCompVisualVtbl},
		content:         s.tree.content,
		failOnce:        map[string]uintptr{},
	}
	u.children = []uintptr{uintptr(unsafe.Pointer(u.content))}
	u.painter = &fakeBgPainter{t: t, u: u}
	theFakeUnderlays = u
	t.Cleanup(func() { theFakeUnderlays = nil })

	s.tree.root = u.root
	f.take()
	return &compositionHost{tree: s.tree, hooks: &s.infra.hooks, painter: u.painter}, u
}

// The helpers below make room on the stack first, like the fixture: a fake's callback must not grow
// the stack that its caller's arguments are on.

func mustCreateUnderlay(t *testing.T, h *compositionHost) uintptr {
	t.Helper()
	ensureFakeCOMStack()
	v, err := h.CreateUnderlayVisual()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustSetBackground(t *testing.T, h *compositionHost, visual uintptr, c color.Color) {
	t.Helper()
	ensureFakeCOMStack()
	if err := h.SetUnderlayVisualBackground(visual, c); err != nil {
		t.Fatal(err)
	}
}

func mustSetBounds(t *testing.T, h *compositionHost, visual uintptr, bounds, clip image.Rectangle, visible bool) {
	t.Helper()
	ensureFakeCOMStack()
	if err := h.SetUnderlayVisualBounds(visual, bounds, clip, visible); err != nil {
		t.Fatal(err)
	}
}

func mustCommit(t *testing.T, h *compositionHost) {
	t.Helper()
	ensureFakeCOMStack()
	if err := h.CommitDComp(); err != nil {
		t.Fatal(err)
	}
}

var (
	bgRed   = color.RGBA{R: 0xff, A: 0xff}
	bgGreen = color.RGBA{G: 0xff, A: 0xff}
	bgBlue  = color.RGBA{B: 0xff, A: 0xff}
)

// The methods are called by their places in IDCompositionVisual's table, which dcomp.h gives: the
// overloads of a method are in the reverse order of their declarations.
func TestDCompVisualVtblSlots(t *testing.T) {
	const ptr = unsafe.Sizeof(uintptr(0))
	var v _IDCompositionVisual_Vtbl
	for _, tc := range []struct {
		name   string
		offset uintptr
		slot   uintptr
	}{
		{"QueryInterface", unsafe.Offsetof(v.QueryInterface), 0},
		{"Release", unsafe.Offsetof(v.Release), 2},
		{"SetOffsetX", unsafe.Offsetof(v.SetOffsetX), 4},
		{"SetOffsetY", unsafe.Offsetof(v.SetOffsetY), 6},
		{"SetTransform(IDCompositionTransform*)", unsafe.Offsetof(v.SetTransform_Object), 7},
		{"SetTransform(const D2D_MATRIX_3X2_F&)", unsafe.Offsetof(v.SetTransform), 8},
		{"SetTransformParent", unsafe.Offsetof(v.SetTransformParent), 9},
		{"SetEffect", unsafe.Offsetof(v.SetEffect), 10},
		{"SetBitmapInterpolationMode", unsafe.Offsetof(v.SetBitmapInterpolationMode), 11},
		{"SetBorderMode", unsafe.Offsetof(v.SetBorderMode), 12},
		{"SetClip(IDCompositionClip*)", unsafe.Offsetof(v.SetClip_Object), 13},
		{"SetClip(const D2D_RECT_F&)", unsafe.Offsetof(v.SetClip), 14},
		{"SetContent", unsafe.Offsetof(v.SetContent), 15},
		{"AddVisual", unsafe.Offsetof(v.AddVisual), 16},
		{"RemoveVisual", unsafe.Offsetof(v.RemoveVisual), 17},
	} {
		if got := tc.offset / ptr; got != tc.slot {
			t.Errorf("IDCompositionVisual::%s is at slot %d, want %d", tc.name, got, tc.slot)
		}
	}
	if got := unsafe.Offsetof(_ID3D11DeviceContext_Vtbl{}.ClearRenderTargetView) / ptr; got != 50 {
		t.Errorf("ID3D11DeviceContext::ClearRenderTargetView is at slot %d, want 50", got)
	}
	if got := unsafe.Offsetof(_IDXGIFactory4_Vtbl{}.CreateSwapChainForComposition) / ptr; got != 24 {
		t.Errorf("IDXGIFactory2::CreateSwapChainForComposition is at slot %d, want 24", got)
	}
	if _DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR != 0 || _DCOMPOSITION_BORDER_MODE_HARD != 1 {
		t.Error("the DirectComposition modes do not have the values of dcomptypes.h")
	}
}

func TestComputeUnderlayGeometry(t *testing.T) {
	b := image.Rect(100, 50, 500, 350)
	vis := func(x, y, w, h float32) underlayVisRect {
		return underlayVisRect{visible: true, x: x, y: y, w: w, h: h}
	}
	for _, tc := range []struct {
		name    string
		bounds  image.Rectangle
		clip    image.Rectangle
		visible bool
		want    underlayGeometry
	}{
		{"no clip", b, image.Rectangle{}, true, underlayGeometry{_D2D_RECT_F{Right: 400, Bottom: 300}, vis(100, 50, 400, 300)}},
		{"hidden", b, image.Rectangle{}, false, underlayGeometry{}},
		{"hidden with a clip", b, image.Rect(0, 0, 1000, 1000), false, underlayGeometry{}},
		{"empty bounds", image.Rect(100, 50, 100, 350), image.Rectangle{}, true, underlayGeometry{}},
		{"partial", b, image.Rect(0, 100, 300, 1000), true, underlayGeometry{_D2D_RECT_F{Left: 0, Top: 50, Right: 200, Bottom: 300}, vis(100, 100, 200, 250)}},
		{"inside", b, image.Rect(200, 100, 300, 200), true, underlayGeometry{_D2D_RECT_F{Left: 100, Top: 50, Right: 200, Bottom: 150}, vis(200, 100, 100, 100)}},
		{"around", b, image.Rect(-1000, -1000, 1000, 1000), true, underlayGeometry{_D2D_RECT_F{Right: 400, Bottom: 300}, vis(100, 50, 400, 300)}},
		{"outside", b, image.Rect(600, 0, 700, 100), true, underlayGeometry{}},
		{"touching", b, image.Rect(500, 50, 600, 350), true, underlayGeometry{}},
		{"negative origin", image.Rect(-300, -200, 100, 100), image.Rect(-50, -50, 50, 50), true,
			underlayGeometry{_D2D_RECT_F{Left: 250, Top: 150, Right: 350, Bottom: 250}, vis(-50, -50, 100, 100)}},
		// The width of the bounds does not fit a 32-bit int, and neither does that of the clip.
		{"all of int32", image.Rect(math.MinInt32, 0, math.MaxInt32, 100), image.Rect(math.MinInt32, 10, math.MaxInt32, 20), true,
			underlayGeometry{_D2D_RECT_F{Left: 0, Top: 10, Right: 4294967295, Bottom: 20}, vis(math.MinInt32, 10, 4294967295, 10)}},
		// Far from the origin of the bounds, a float32 does not tell the edges of the clip apart.
		{"imprecise", image.Rect(0, 0, math.MaxInt32, 100), image.Rect(math.MaxInt32-3, 0, math.MaxInt32-1, 100), true, underlayGeometry{}},
	} {
		got := computeUnderlayGeometry(tc.bounds, tc.clip, tc.visible)
		if got != tc.want {
			t.Errorf("%s: computeUnderlayGeometry = %+v, want %+v", tc.name, got, tc.want)
		}
		if empty := got.hostClip == (_D2D_RECT_F{}); empty != !got.vis.visible {
			t.Errorf("%s: the host's clip %+v and the background's rectangle %+v do not agree", tc.name, got.hostClip, got.vis)
		}
	}
}

// A clip that the narrowing to 32 bits leaves nothing of must hide the underlay, not show all of its
// bounds as an empty clip does.
func TestComputeUnderlayGeometryBeyondInt32(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("the coordinates need a 64-bit int")
	}
	// Not constants, for a 32-bit int to compile.
	two31 := int64(1) << 31
	at := func(v int64) int { return int(v) }

	for _, tc := range []struct {
		name   string
		bounds image.Rectangle
		clip   image.Rectangle
		want   underlayGeometry
	}{
		{"a clip beyond int32", image.Rect(0, 0, at(two31+100), 100), image.Rect(at(two31+1), 0, at(two31+2), 100), underlayGeometry{}},
		{"a clip below int32", image.Rect(at(-two31-100), 0, 0, 100), image.Rect(at(-two31-2), 0, at(-two31-1), 100), underlayGeometry{}},
		{"bounds beyond int32", image.Rect(at(two31+10), 0, at(two31+100), 100), image.Rectangle{}, underlayGeometry{}},
		{"bounds across int32", image.Rect(at(two31-256), 0, at(two31+256), 100), image.Rectangle{},
			underlayGeometry{_D2D_RECT_F{Right: 255, Bottom: 100}, underlayVisRect{visible: true, x: float32(two31 - 256), w: 255, h: 100}}},
		{"the extremes", image.Rect(math.MinInt, math.MinInt, math.MaxInt, math.MaxInt), image.Rect(0, 0, 10, 10), underlayGeometry{}},
	} {
		if got := computeUnderlayGeometry(tc.bounds, tc.clip, true); got != tc.want {
			t.Errorf("%s: computeUnderlayGeometry = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// The same through the host: neither the visual nor its background shows anything.
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	mustSetBackground(t, h, v, bgRed)
	u.take()
	mustSetBounds(t, h, v, image.Rect(0, 0, at(two31+100), 100), image.Rect(at(two31+1), 0, at(two31+2), 100), true)
	checkEvents(t, "a clip beyond int32", u.take(),
		"v0.transform [1 0 0 1 0 0]", "v0.clip [0 0 0 0]", "v1.transform [1 0 0 1 0 0]", "v1.clip [0 0 0 0]")
}

// A background is right below its underlay, whatever else the root holds.
func TestUnderlayBackgroundZOrder(t *testing.T) {
	h, u := newFakeUnderlays(t)
	a, b := mustCreateUnderlay(t, h), mustCreateUnderlay(t, h)
	checkEvents(t, "underlays", u.take(), "create v0", "add v0 below content", "create v1", "add v1 below content")
	u.checkOrder(t, "underlays", "v0", "v1", "content")

	mustSetBackground(t, h, b, bgRed)
	checkEvents(t, "background of the upper underlay", u.take(),
		"paint sc1 #ff0000", "create v2", "v2.interpolation 0", "v2.border 1", "v2.content sc1",
		"v2.transform [1 0 0 1 0 0]", "v2.clip [0 0 0 0]", "add v2 below v1")
	u.checkOrder(t, "background of the upper underlay", "v0", "v2", "v1", "content")

	mustSetBackground(t, h, a, bgBlue)
	checkEvents(t, "background of the lower underlay", u.take(),
		"paint sc2 #0000ff", "create v3", "v3.interpolation 0", "v3.border 1", "v3.content sc2",
		"v3.transform [1 0 0 1 0 0]", "v3.clip [0 0 0 0]", "add v3 below v0")
	u.checkOrder(t, "background of the lower underlay", "v3", "v0", "v2", "v1", "content")

	c := mustCreateUnderlay(t, h)
	u.checkOrder(t, "a third underlay", "v3", "v0", "v2", "v1", "v4", "content")

	// Another color keeps the visual and its place.
	u.take()
	mustSetBackground(t, h, b, bgGreen)
	checkEvents(t, "another color", u.take(), "paint sc3 #00ff00", "v2.content sc3")
	u.checkOrder(t, "another color", "v3", "v0", "v2", "v1", "v4", "content")

	mustSetBackground(t, h, a, nil)
	u.checkOrder(t, "without the lower background", "v0", "v2", "v1", "v4", "content")
	h.RemoveUnderlayVisual(b)
	u.checkOrder(t, "without the upper underlay", "v0", "v4", "content")
	mustSetBackground(t, h, c, bgRed)
	mustSetBackground(t, h, a, bgRed)
	u.checkOrder(t, "backgrounds again", "v6", "v0", "v5", "v4", "content")
}

// The background covers what the underlay shows of the window: nothing before the underlay is placed,
// and then the same rectangle as the underlay through each move, clip, hide and show.
func TestUnderlayBackgroundFollowsBounds(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	mustSetBackground(t, h, v, bgRed)
	checkEvents(t, "background before the bounds", u.take(),
		"create v0", "add v0 below content",
		"paint sc1 #ff0000", "create v1", "v1.interpolation 0", "v1.border 1", "v1.content sc1",
		"v1.transform [1 0 0 1 0 0]", "v1.clip [0 0 0 0]", "add v1 below v0")

	bounds := image.Rect(10, 20, 110, 220)
	shown := []string{"v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 100 200]", "v1.transform [100 0 0 200 10 20]", "v1.clip [0 0 1 1]"}
	hidden := []string{"v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 0 0]", "v1.transform [1 0 0 1 0 0]", "v1.clip [0 0 0 0]"}
	for _, tc := range []struct {
		what    string
		bounds  image.Rectangle
		clip    image.Rectangle
		visible bool
		want    []string
		vis     underlayVisRect
	}{
		{"placed", bounds, image.Rectangle{}, true, shown, underlayVisRect{true, 10, 20, 100, 200}},
		{"moved", image.Rect(-30, 40, 270, 140), image.Rectangle{}, true,
			[]string{"v0.transform [1 0 0 1 -30 40]", "v0.clip [0 0 300 100]", "v1.transform [300 0 0 100 -30 40]", "v1.clip [0 0 1 1]"},
			underlayVisRect{true, -30, 40, 300, 100}},
		{"clipped", bounds, image.Rect(50, 50, 80, 300), true,
			[]string{"v0.transform [1 0 0 1 10 20]", "v0.clip [40 30 70 200]", "v1.transform [30 0 0 170 50 50]", "v1.clip [0 0 1 1]"},
			underlayVisRect{true, 50, 50, 30, 170}},
		{"hidden", bounds, image.Rectangle{}, false, hidden, underlayVisRect{}},
		{"shown again", bounds, image.Rectangle{}, true, shown, underlayVisRect{true, 10, 20, 100, 200}},
		{"clipped away", bounds, image.Rect(500, 500, 600, 600), true, hidden, underlayVisRect{}},
	} {
		mustSetBounds(t, h, v, tc.bounds, tc.clip, tc.visible)
		checkEvents(t, tc.what, u.take(), tc.want...)
		e := u.tree.underlays[0]
		if !e.hasBounds || e.bounds != tc.bounds || e.clip != tc.clip || e.visible != tc.visible || e.visRect != tc.vis {
			t.Errorf("%s: the underlay is at %v in %v, visible %t, showing in %+v, want %+v", tc.what, e.bounds, e.clip, e.visible, e.visRect, tc.vis)
		}
	}

	// A background set after the bounds shows there at once.
	w := mustCreateUnderlay(t, h)
	mustSetBounds(t, h, w, image.Rect(0, 0, 300, 400), image.Rect(100, 0, 1000, 1000), true)
	mustSetBackground(t, h, w, bgBlue)
	checkEvents(t, "background after the bounds", u.take(),
		"create v2", "add v2 below content", "v2.transform [1 0 0 1 0 0]", "v2.clip [100 0 300 400]",
		"paint sc2 #0000ff", "create v3", "v3.interpolation 0", "v3.border 1", "v3.content sc2",
		"v3.transform [200 0 0 400 100 0]", "v3.clip [0 0 1 1]", "add v3 below v2")

	// An underlay without a background is placed alone.
	h.RemoveUnderlayVisual(v)
	x := mustCreateUnderlay(t, h)
	u.take()
	mustSetBounds(t, h, x, bounds, image.Rectangle{}, true)
	checkEvents(t, "no background", u.take(), "v4.transform [1 0 0 1 10 20]", "v4.clip [0 0 100 200]")
}

// A color is only painted if the underlay does not show it yet, and each one in a swap chain of its
// own. The replaced ones are released by the next commit that succeeds, the host's here.
func TestUnderlayBackgroundColors(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	mustSetBackground(t, h, v, bgRed)
	u.take()

	// The same color, also written another way.
	mustSetBackground(t, h, v, bgRed)
	mustSetBackground(t, h, v, color.NRGBA{R: 0xff, A: 0xff})
	mustSetBackground(t, h, v, color.NRGBA64{R: 0xffff, A: 0xffff})
	checkEvents(t, "the same color", u.take())
	if len(u.painter.painted) != 1 {
		t.Errorf("%d colors were painted, want 1", len(u.painter.painted))
	}
	mustCommit(t, h)
	u.take()

	mustSetBackground(t, h, v, bgGreen)
	checkEvents(t, "the second color", u.take(), "paint sc2 #00ff00", "v1.content sc2")
	mustSetBackground(t, h, v, bgBlue)
	checkEvents(t, "the third color", u.take(), "paint sc3 #0000ff", "v1.content sc3")
	u.checkReleased(t, "before the commit", 0, 0, 0)
	if e := u.tree.underlays[0]; e.bgSwapChain != u.chains[3] || e.bgRGB != [3]uint8{0, 0, 0xff} || len(u.tree.retiredBg) != 2 {
		t.Errorf("the underlay shows %s in %v with %d swap chains to release, want sc3 in blue with 2", u.name(uintptr(unsafe.Pointer(e.bgSwapChain))), e.bgRGB, len(u.tree.retiredBg))
	}

	// The window keeps showing the first color until a commit succeeds.
	u.commitHR = fakeE_FAIL
	if err := h.CommitDComp(); err == nil {
		t.Error("CommitDComp succeeded, want the failure of the commit")
	}
	checkEvents(t, "the failed commit", u.take(), "commit")
	u.checkReleased(t, "after the failed commit", 0, 0, 0)
	u.commitHR = 0
	mustCommit(t, h)
	checkEvents(t, "the commit", u.take(), "commit")
	u.checkReleased(t, "after the commit", 1, 1, 0)
	if len(u.tree.retiredBg) != 0 {
		t.Errorf("%d swap chains are left to release after the commit", len(u.tree.retiredBg))
	}

	// A color that was shown before is painted anew: its swap chain is gone.
	mustSetBackground(t, h, v, bgRed)
	checkEvents(t, "the first color again", u.take(), "paint sc4 #ff0000", "v1.content sc4")
	mustCommit(t, h)
	u.checkReleased(t, "at the end", 1, 1, 1, 0)

	// A translucent color is what it looks like on black, as color.Color's RGBA is premultiplied.
	mustSetBackground(t, h, v, color.NRGBA{R: 0xff, G: 0xff, A: 0x80})
	mustSetBackground(t, h, v, color.RGBA{R: 0x80, G: 0x80, A: 0x80})
	mustSetBackground(t, h, v, color.RGBA{R: 0x80, G: 0x80, A: 0xff})
	mustSetBackground(t, h, v, color.Transparent)
	mustSetBackground(t, h, v, color.Black)
	checkEvents(t, "translucent colors", u.take(), "commit", "paint sc5 #808000", "v1.content sc5", "paint sc6 #000000", "v1.content sc6")
}

// A present that reports the window as occluded might not have shown the color, so the same color is
// painted again until one does.
func TestUnderlayBackgroundRetriesOccludedPaint(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	u.take()

	u.painter.occluded = true
	mustSetBackground(t, h, v, bgRed)
	if e := u.tree.underlays[0]; !e.hasBg || !e.bgDirty {
		t.Errorf("after an occluded present: hasBg = %t, bgDirty = %t, want both", e.hasBg, e.bgDirty)
	}
	mustSetBackground(t, h, v, bgRed)
	u.painter.occluded = false
	mustSetBackground(t, h, v, bgRed)
	if e := u.tree.underlays[0]; !e.hasBg || e.bgDirty {
		t.Errorf("after a visible present: hasBg = %t, bgDirty = %t, want only the former", e.hasBg, e.bgDirty)
	}
	mustSetBackground(t, h, v, bgRed)
	checkEvents(t, "the same color", u.take(),
		"paint sc1 #ff0000", "create v1", "v1.interpolation 0", "v1.border 1", "v1.content sc1",
		"v1.transform [1 0 0 1 0 0]", "v1.clip [0 0 0 0]", "add v1 below v0",
		"paint sc2 #ff0000", "v1.content sc2",
		"paint sc3 #ff0000", "v1.content sc3")
	mustCommit(t, h)
	u.checkReleased(t, "after the commit", 1, 1, 0)
}

// The driver's commits release the replaced swap chains like the host's, and keep them if they fail.
func TestDriverCommitsReleaseReplacedBackgrounds(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	sc0 := u.chains[0]

	for i, tc := range []struct {
		what   string
		commit func() error
		want   []string
		failed []string
	}{
		{"commit", u.tree.commit, []string{"commit"}, []string{"commit"}},
		{"commitFrame", u.tree.commitFrame, []string{"commit"}, []string{"commit"}},
		{"setSwapChain", func() error { return u.tree.setSwapChain(sc0, nil) },
			[]string{"content sc0", "commit"}, []string{"content sc0", "commit", "content nil"}},
	} {
		// Two colors: the first one's swap chain is replaced.
		first, second := 2*i+1, 2*i+2
		mustSetBackground(t, h, v, bgRed)
		mustSetBackground(t, h, v, bgGreen)
		u.take()

		u.commitHR = fakeE_FAIL
		if err := tc.commit(); err == nil {
			t.Errorf("%s succeeded, want the failure of the commit", tc.what)
		}
		checkEvents(t, tc.what+" failing", u.take(), tc.failed...)
		if u.released(first) != 0 || len(u.tree.retiredBg) == 0 {
			t.Errorf("%s: the replaced swap chain was released by a failed commit", tc.what)
		}

		u.commitHR = 0
		if err := tc.commit(); err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		checkEvents(t, tc.what, u.take(), tc.want...)
		if u.released(first) != 1 || u.released(second) != 0 || len(u.tree.retiredBg) != 0 {
			t.Errorf("%s: sc%d was released %d times and sc%d %d times, want 1 and 0", tc.what, first, u.released(first), second, u.released(second))
		}
		// The shown swap chain is replaced by the next round's first color.
	}
}

// In a hook of SyncNextPresent, a new color shows with the frame: the host's commit is left to the
// driver, and the replaced swap chain lives until that one.
func TestSyncNextPresentShowsBackgroundWithFrame(t *testing.T) {
	s, _, f := newFakeHookedSwapChain(t)
	h, u := newFakeUnderlaysFor(t, s, f)
	v := mustCreateUnderlay(t, h)
	mustSetBackground(t, h, v, bgRed)
	u.take()

	if !h.SyncNextPresent(func() {
		// The hook has a goroutine of its own.
		ensureFakeCOMStack()
		u.events = append(u.events, "hook")
		if err := h.SetUnderlayVisualBackground(v, bgGreen); err != nil {
			t.Error(err)
		}
		if err := h.SetUnderlayVisualBounds(v, image.Rect(0, 0, 10, 10), image.Rectangle{}, true); err != nil {
			t.Error(err)
		}
		if err := h.CommitDComp(); err != nil {
			t.Error(err)
		}
		if u.released(2) != 0 {
			t.Error("the replaced swap chain was released in the hook, before the frame's commit")
		}
	}) {
		t.Fatal("SyncNextPresent = false, want true")
	}
	if err := f.drawAndPresent(t, s); err != nil {
		t.Fatal(err)
	}
	// sc0 is the shown swap chain and sc1 the spare one that the frame goes to. sc2 is red.
	checkEvents(t, "the frame", u.take(),
		"wait commit", "present sc1", "wait", "hook",
		"paint sc3 #00ff00", "v1.content sc3",
		"v0.transform [1 0 0 1 0 0]", "v0.clip [0 0 10 10]", "v1.transform [10 0 0 10 0 0]", "v1.clip [0 0 1 1]",
		"content sc1", "commit")
	if u.released(2) != 1 || u.released(3) != 0 {
		t.Errorf("after the frame: the replaced swap chain was released %d times and the new one %d times, want 1 and 0", u.released(2), u.released(3))
	}
}

func TestUnderlayBackgroundRemoval(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	u.take()

	// Nothing to remove.
	mustSetBackground(t, h, v, nil)
	checkEvents(t, "no background", u.take())

	mustSetBackground(t, h, v, bgRed)
	u.take()
	mustSetBackground(t, h, v, nil)
	checkEvents(t, "removal", u.take(), "remove v1", "v1.content nil", "v1.release")
	u.checkOrder(t, "removal", "v0", "content")
	u.checkReleased(t, "before the commit", 0)
	if e := u.tree.underlays[0]; e.hasBg || e.bgVisual != nil || e.bgSwapChain != nil || e.bgDirty {
		t.Errorf("the underlay still has a background: %+v", e)
	}
	mustSetBackground(t, h, v, nil)
	checkEvents(t, "removal again", u.take())
	mustCommit(t, h)
	u.checkReleased(t, "after the commit", 1)

	// The color that was removed is painted anew.
	u.take()
	mustSetBackground(t, h, v, bgRed)
	checkEvents(t, "the color again", u.take(),
		"paint sc2 #ff0000", "create v2", "v2.interpolation 0", "v2.border 1", "v2.content sc2",
		"v2.transform [1 0 0 1 0 0]", "v2.clip [0 0 0 0]", "add v2 below v0")

	// A visual that cannot leave the tree stays the underlay's, for another try.
	u.failOnce["remove v2"] = fakeE_FAIL
	if err := h.SetUnderlayVisualBackground(v, nil); err == nil {
		t.Error("the removal succeeded, want the failure of RemoveVisual")
	}
	checkEvents(t, "failed removal", u.take(), "remove v2")
	if e := u.tree.underlays[0]; !e.hasBg || e.bgVisual != u.visuals[2] || e.bgSwapChain != u.chains[2] || len(u.tree.retiredBg) != 0 {
		t.Errorf("the underlay lost its background by a failed removal: %+v", e)
	}
	u.checkOrder(t, "failed removal", "v2", "v0", "content")
	mustSetBackground(t, h, v, nil)
	checkEvents(t, "removal after the failure", u.take(), "remove v2", "v2.content nil", "v2.release")

	// An unknown visual is an error of its own, not a lack of support.
	for _, c := range []color.Color{nil, bgRed} {
		for _, visual := range []uintptr{0, 12345} {
			err := h.SetUnderlayVisualBackground(visual, c)
			if !errors.Is(err, errUnknownUnderlay) || errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("SetUnderlayVisualBackground(%#x, %v) = %v, want %v", visual, c, err, errUnknownUnderlay)
			}
		}
	}
	checkEvents(t, "unknown visuals", u.take())

	// Without a tree, the surface has no underlays at all.
	none := &compositionHost{painter: u.painter}
	for _, c := range []color.Color{nil, bgRed} {
		if err := none.SetUnderlayVisualBackground(v, c); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("SetUnderlayVisualBackground(%v) without a tree = %v, want ErrUnsupported", c, err)
		}
	}
}

func TestRemoveUnderlayVisualRemovesBackground(t *testing.T) {
	h, u := newFakeUnderlays(t)
	a, b := mustCreateUnderlay(t, h), mustCreateUnderlay(t, h)
	mustSetBackground(t, h, a, bgRed)
	mustSetBackground(t, h, b, bgBlue)
	mustCommit(t, h)
	u.take()

	h.RemoveUnderlayVisual(a)
	checkEvents(t, "removal", u.take(), "remove v2", "v2.content nil", "v2.release", "remove v0", "v0.release")
	u.checkOrder(t, "removal", "v3", "v1", "content")
	u.checkReleased(t, "before the commit", 0, 0)
	if len(u.tree.underlays) != 1 || u.tree.underlays[0].visual != u.visuals[1] {
		t.Errorf("%d underlays are left, want the second one", len(u.tree.underlays))
	}
	mustCommit(t, h)
	u.checkReleased(t, "after the commit", 1, 0)

	// The removed visual is unknown from now on.
	if err := h.SetUnderlayVisualBackground(a, bgRed); !errors.Is(err, errUnknownUnderlay) {
		t.Errorf("SetUnderlayVisualBackground of a removed visual = %v, want %v", err, errUnknownUnderlay)
	}
	if err := h.SetUnderlayVisualBounds(a, image.Rect(0, 0, 1, 1), image.Rectangle{}, true); !errors.Is(err, errUnknownUnderlay) {
		t.Errorf("SetUnderlayVisualBounds of a removed visual = %v, want %v", err, errUnknownUnderlay)
	}

	// A background whose RemoveVisual fails stays owned in pendingBgRemoval (neither cleared nor
	// forgotten) and is retried before the next commit so an orphan background cannot remain.
	u.take()
	u.failOnce["remove v3"] = fakeE_FAIL
	h.RemoveUnderlayVisual(b)
	checkEvents(t, "removal with failed bg detach", u.take(), "remove v3", "remove v1", "v1.release")
	if len(u.tree.pendingBgRemoval) != 1 {
		t.Fatalf("pendingBgRemoval = %d, want 1", len(u.tree.pendingBgRemoval))
	}
	u.checkReleased(t, "while pending bg removal", 1, 0)
	// Next commit retries detaching v3, clears/releases it, commits, and drains sc2.
	mustCommit(t, h)
	checkEvents(t, "retry on commit", u.take(), "remove v3", "v3.content nil", "v3.release", "commit")
	if len(u.tree.pendingBgRemoval) != 0 {
		t.Fatalf("pendingBgRemoval after commit = %d, want 0", len(u.tree.pendingBgRemoval))
	}
	u.checkReleased(t, "at the end", 1, 1)
}

// If placing the background fails, the underlay goes back to where it was, so that a commit never shows
// one without the other.
func TestSetUnderlayVisualBoundsRestoresOnFailure(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	u.take()
	first, second := image.Rect(10, 20, 110, 220), image.Rect(30, 40, 60, 90)

	// A new visual has no clip to go back to.
	u.failOnce["v0.clip ["] = fakeE_FAIL
	if err := h.SetUnderlayVisualBounds(v, first, image.Rectangle{}, true); err == nil {
		t.Error("SetUnderlayVisualBounds succeeded, want the failure of SetClip")
	}
	checkEvents(t, "the first bounds failing", u.take(),
		"v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 100 200]", "v0.transform [1 0 0 1 0 0]", "v0.clip none")
	if e := u.tree.underlays[0]; e.hasBounds || e.visRect.visible {
		t.Errorf("the underlay counts as placed after a failure: %+v", e)
	}

	mustSetBounds(t, h, v, first, image.Rectangle{}, true)
	mustSetBackground(t, h, v, bgRed)
	u.take()
	old := []string{"v1.transform [100 0 0 200 10 20]", "v1.clip [0 0 1 1]", "v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 100 200]"}
	for _, tc := range []struct {
		fail string
		want []string
	}{
		{"v0.transform", []string{"v0.transform [1 0 0 1 30 40]", "v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 100 200]"}},
		{"v0.clip", []string{"v0.transform [1 0 0 1 30 40]", "v0.clip [0 0 30 50]", "v0.transform [1 0 0 1 10 20]", "v0.clip [0 0 100 200]"}},
		{"v1.transform", append([]string{"v0.transform [1 0 0 1 30 40]", "v0.clip [0 0 30 50]", "v1.transform [30 0 0 50 30 40]"}, old...)},
		{"v1.clip", append([]string{"v0.transform [1 0 0 1 30 40]", "v0.clip [0 0 30 50]", "v1.transform [30 0 0 50 30 40]", "v1.clip [0 0 1 1]"}, old...)},
	} {
		u.failOnce[tc.fail] = fakeE_FAIL
		if err := h.SetUnderlayVisualBounds(v, second, image.Rectangle{}, true); err == nil {
			t.Errorf("%s: SetUnderlayVisualBounds succeeded, want the failure", tc.fail)
		}
		checkEvents(t, tc.fail+" failing", u.take(), tc.want...)
		if e := u.tree.underlays[0]; !e.hasBounds || e.bounds != first || e.visRect != (underlayVisRect{true, 10, 20, 100, 200}) {
			t.Errorf("%s: the underlay counts as moved after a failure: %+v", tc.fail, e)
		}
	}

	// A failure to go back is reported with the first one.
	u.failOnce["v1.clip"] = fakeE_FAIL
	u.failOnce["v0.clip [0 0 100 200]"] = 0x80070057
	err := h.SetUnderlayVisualBounds(v, second, image.Rectangle{}, true)
	if err == nil || !strings.Contains(err.Error(), "\n") {
		t.Errorf("SetUnderlayVisualBounds = %v, want both failures", err)
	}
	u.take()

	// The next call places both again.
	mustSetBounds(t, h, v, second, image.Rectangle{}, true)
	checkEvents(t, "after the failures", u.take(),
		"v0.transform [1 0 0 1 30 40]", "v0.clip [0 0 30 50]", "v1.transform [30 0 0 50 30 40]", "v1.clip [0 0 1 1]")
}

// A background that cannot be set up leaves nothing behind: no visual in the tree and no swap chain.
func TestSetUnderlayVisualBackgroundRollsBack(t *testing.T) {
	for _, step := range []string{"create v1", "v1.interpolation", "v1.border", "v1.content", "v1.transform", "v1.clip", "add v1"} {
		t.Run(step, func(t *testing.T) {
			h, u := newFakeUnderlays(t)
			v := mustCreateUnderlay(t, h)
			u.take()

			u.failOnce[step] = fakeE_FAIL
			if err := h.SetUnderlayVisualBackground(v, bgRed); err == nil {
				t.Fatal("SetUnderlayVisualBackground succeeded, want the failure")
			}
			events := u.take()
			if step != "create v1" && (len(events) == 0 || events[len(events)-1] != "v1.release") {
				t.Errorf("the visual was not released last: %q", events)
			}
			if slices.Contains(events, "add v1 below v0") != (step == "add v1") {
				t.Errorf("the visual joined the tree before it was set up: %q", events)
			}
			u.checkOrder(t, "after the failure", "v0", "content")
			u.checkReleased(t, "after the failure", 1)
			if e := u.tree.underlays[0]; e.hasBg || e.bgVisual != nil || e.bgSwapChain != nil || len(u.tree.retiredBg) != 0 {
				t.Errorf("the underlay has a background after the failure: %+v", e)
			}

			// The next try is not held up by what the failed one left.
			mustSetBackground(t, h, v, bgRed)
			if got := u.order(); len(got) != 3 || got[1] != "v0" {
				t.Errorf("after another try, the root's children are %q, want the background below v0", got)
			}
			u.checkReleased(t, "after another try", 1, 0)
		})
	}

	t.Run("another color", func(t *testing.T) {
		h, u := newFakeUnderlays(t)
		v := mustCreateUnderlay(t, h)
		mustSetBackground(t, h, v, bgRed)
		u.take()

		u.failOnce["v1.content sc2"] = fakeE_FAIL
		if err := h.SetUnderlayVisualBackground(v, bgGreen); err == nil {
			t.Fatal("SetUnderlayVisualBackground succeeded, want the failure of SetContent")
		}
		checkEvents(t, "the failure", u.take(), "paint sc2 #00ff00", "v1.content sc2")
		u.checkReleased(t, "after the failure", 0, 1)
		if e := u.tree.underlays[0]; e.bgSwapChain != u.chains[1] || e.bgRGB != [3]uint8{0xff, 0, 0} || len(u.tree.retiredBg) != 0 {
			t.Errorf("the underlay does not show its first color any more: %+v", e)
		}
		// The first color is still shown, so it needs no painting.
		mustSetBackground(t, h, v, bgRed)
		checkEvents(t, "the first color", u.take())
	})

	t.Run("painter", func(t *testing.T) {
		h, u := newFakeUnderlays(t)
		v := mustCreateUnderlay(t, h)
		u.take()

		u.painter.err = errors.New("no GPU")
		if err := h.SetUnderlayVisualBackground(v, bgRed); !errors.Is(err, u.painter.err) {
			t.Errorf("SetUnderlayVisualBackground = %v, want the painter's error", err)
		}
		checkEvents(t, "the failure", u.take())
		if e := u.tree.underlays[0]; e.hasBg {
			t.Errorf("the underlay has a background that was not painted: %+v", e)
		}
	})
}

// The tree is not locked while a background is painted, so anything can happen to it meanwhile. The
// painted swap chain must not get to another underlay than the one it was painted for.
func TestUnderlayBackgroundPaintedWhileTreeChanges(t *testing.T) {
	for _, tc := range []struct {
		what   string
		during func(h *compositionHost, u *fakeUnderlays, v uintptr)
		want   error
	}{
		{"removed", func(h *compositionHost, u *fakeUnderlays, v uintptr) { h.RemoveUnderlayVisual(v) }, errUnknownUnderlay},
		{"replaced at the same address", func(h *compositionHost, u *fakeUnderlays, v uintptr) {
			u.tree.mu.Lock()
			defer u.tree.mu.Unlock()
			u.tree.nextGen++
			u.tree.underlays[0].gen = u.tree.nextGen
		}, errUnknownUnderlay},
		{"released", func(h *compositionHost, u *fakeUnderlays, v uintptr) { h.releaseTree() }, errors.ErrUnsupported},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h, u := newFakeUnderlays(t)
			v := mustCreateUnderlay(t, h)
			u.painter.during = func() { tc.during(h, u, v) }
			if err := h.SetUnderlayVisualBackground(v, bgRed); !errors.Is(err, tc.want) {
				t.Errorf("SetUnderlayVisualBackground = %v, want %v", err, tc.want)
			}
			u.checkReleased(t, "after the failure", 1)
			if slices.ContainsFunc(u.take(), func(e string) bool { return strings.HasPrefix(e, "create v1") }) {
				t.Error("a background was set up for an underlay that is gone")
			}
		})
	}

	// Another call for the same underlay meanwhile: the one that ends last is shown.
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	u.take()
	u.painter.during = func() {
		u.painter.during = nil
		mustSetBackground(t, h, v, bgBlue)
	}
	mustSetBackground(t, h, v, bgRed)
	checkEvents(t, "two calls", u.take(),
		"paint sc1 #ff0000",
		"paint sc2 #0000ff", "create v1", "v1.interpolation 0", "v1.border 1", "v1.content sc2",
		"v1.transform [1 0 0 1 0 0]", "v1.clip [0 0 0 0]", "add v1 below v0",
		"v1.content sc1")
	if e := u.tree.underlays[0]; e.bgSwapChain != u.chains[1] || e.bgRGB != [3]uint8{0xff, 0, 0} {
		t.Errorf("the underlay shows %v, want the color of the call that ended last", e.bgRGB)
	}
	mustCommit(t, h)
	u.checkReleased(t, "after the commit", 0, 1)
}

// A closed painter paints nothing, not even the color that is shown. Removing needs no painter.
func TestUnderlayBackgroundWithClosedPainter(t *testing.T) {
	h, u := newFakeUnderlays(t)
	v := mustCreateUnderlay(t, h)
	mustSetBackground(t, h, v, bgRed)
	u.take()

	u.painter.close()
	for _, c := range []color.Color{bgRed, bgBlue} {
		if err := h.SetUnderlayVisualBackground(v, c); !errors.Is(err, errDCompPainterClosed) {
			t.Errorf("SetUnderlayVisualBackground(%v) with a closed painter = %v, want %v", c, err, errDCompPainterClosed)
		}
	}
	checkEvents(t, "closed painter", u.take())
	mustSetBackground(t, h, v, nil)
	checkEvents(t, "removal", u.take(), "remove v1", "v1.content nil", "v1.release")

	none := &compositionHost{tree: u.tree, hooks: h.hooks}
	if err := none.SetUnderlayVisualBackground(v, bgRed); err == nil {
		t.Error("SetUnderlayVisualBackground without a painter succeeded")
	}
}

// Releasing the tree releases the backgrounds and what was left to release, by itself: the painter
// might be closed by then.
func TestTreeReleaseReleasesBackgrounds(t *testing.T) {
	h, u := newFakeUnderlays(t)
	a, b := mustCreateUnderlay(t, h), mustCreateUnderlay(t, h)
	mustSetBackground(t, h, a, bgRed)
	mustSetBackground(t, h, b, bgBlue)
	mustSetBackground(t, h, b, bgGreen)
	u.take()
	u.painter.close()

	h.releaseTree()
	checkEvents(t, "release", u.take(),
		"remove v2", "v2.content nil", "v2.release", "remove v0", "v0.release",
		"remove v3", "v3.content nil", "v3.release", "remove v1", "v1.release",
		"commit", "content.release", "root.release", "device.release")
	u.checkReleased(t, "release", 1, 1, 1)
	if len(u.painter.painted) != 3 {
		t.Errorf("%d colors were painted, want 3: the release must not paint", len(u.painter.painted))
	}

	h.releaseTree()
	checkEvents(t, "release again", u.take())
	u.checkReleased(t, "release again", 1, 1, 1)
	if h.SupportsUnderlay() || h.DCompDevice() != 0 {
		t.Error("the released tree still counts as one")
	}
	if err := h.SetUnderlayVisualBackground(a, nil); err != nil {
		t.Errorf("removing a background from a released tree: %v", err)
	}
	h.RemoveUnderlayVisual(a)
	checkEvents(t, "after the release", u.take())
}

func TestDCompTreeSet(t *testing.T) {
	var set dcompTreeSet
	a, b := &dcompTree{}, &dcompTree{}
	if !set.add(a) || !set.add(nil) || !set.add(b) {
		t.Fatal("add = false before close")
	}
	if !slices.Equal(set.trees, []*dcompTree{a, b}) {
		t.Errorf("the set holds %d trees, want 2", len(set.trees))
	}
	set.remove(a)
	set.remove(a)
	if !slices.Equal(set.trees, []*dcompTree{b}) {
		t.Errorf("the set holds %d trees after a removal, want 1", len(set.trees))
	}
	// The trees have nothing to release, so no fake is needed.
	var hooks syncHooks
	hooks.setRunner(func(f func()) { f() })
	if !hooks.add(b, func() {}) {
		t.Fatal("the hook was refused")
	}
	set.close(&hooks)
	set.close(nil)
	if len(set.trees) != 0 || hooks.queuedFor(b) {
		t.Error("close left a tree or its hook")
	}
	if set.add(a) || set.add(nil) {
		t.Error("add = true after close")
	}
}

// Close releases the trees of all the surfaces, also of one that never had a screen image, and closes
// the painter. Afterwards no color is set, a background is removed without an error, and a surface
// that is disposed late does no harm.
func TestCloseReleasesUnderlayBackgroundsBeforeFirstScreen(t *testing.T) {
	for _, version := range []string{"11", "12"} {
		t.Run("Direct3D"+version, func(t *testing.T) {
			s, f := newFakeCompositionSwapChain(t)
			_, u := newFakeUnderlaysFor(t, s, f)
			tree := s.tree

			// The surface is made as NewSurface does, with the fake tree instead of a window's.
			var h *compositionHost
			var closeGraphics func() error
			var dispose func()
			switch version {
			case "11":
				g, _ := newFakeGraphics11(t)
				g.bgPainter = u.painter
				surface := &surface11{
					compositionHost: compositionHost{tree: tree, hooks: &g.graphicsInfra.hooks, painter: g.bgPainter, liveTrees: &g.liveTrees},
					graphics:        g,
				}
				h, closeGraphics, dispose = &surface.compositionHost, g.Close, surface.Dispose
				if !g.liveTrees.add(tree) {
					t.Fatal("the tree was refused")
				}
			case "12":
				g, _ := newFakeGraphics12(t)
				g.graphicsInfra.graphicsInfraResources = &graphicsInfraResources{}
				g.bgPainter = u.painter
				surface := &surface12{
					compositionHost: compositionHost{tree: tree, hooks: &g.graphicsInfra.hooks, painter: g.bgPainter, liveTrees: &g.liveTrees},
					graphics:        g,
				}
				h, closeGraphics, dispose = &surface.compositionHost, g.Close, surface.Dispose
				if !g.liveTrees.add(tree) {
					t.Fatal("the tree was refused")
				}
			}
			ensureFakeCOMStack()

			v := mustCreateUnderlay(t, h)
			mustSetBackground(t, h, v, bgRed)
			mustSetBackground(t, h, v, bgBlue)
			u.take()

			if err := closeGraphics(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			events := u.take()
			for _, want := range []string{"remove v1", "v1.release", "remove v0", "v0.release", "device.release"} {
				if !slices.Contains(events, want) {
					t.Errorf("Close did not release the tree: %q lacks %q", events, want)
				}
			}
			u.checkReleased(t, "after Close", 1, 1)
			if !u.painter.isClosed() {
				t.Error("Close did not close the painter")
			}
			if h.SupportsUnderlay() {
				t.Error("SupportsUnderlay = true after Close")
			}

			for _, c := range []color.Color{bgBlue, bgRed} {
				if err := h.SetUnderlayVisualBackground(v, c); err == nil {
					t.Errorf("SetUnderlayVisualBackground(%v) succeeded after Close", c)
				}
			}
			if err := h.SetUnderlayVisualBackground(v, nil); err != nil {
				t.Errorf("removing a background after Close: %v", err)
			}
			if len(u.painter.painted) != 2 {
				t.Errorf("%d colors were painted, want 2: none after Close", len(u.painter.painted))
			}

			dispose()
			if err := closeGraphics(); err != nil {
				t.Errorf("Close again: %v", err)
			}
			dispose()
			for _, e := range u.take() {
				if strings.HasSuffix(e, ".release") || strings.HasPrefix(e, "remove ") {
					t.Errorf("the tree was released again after Close: %q", e)
				}
			}
			u.checkReleased(t, "at the end", 1, 1)
		})
	}
}

// fakeBgFactory is the IDXGIFactory4 of a dcompSolidPainter11 with fake Direct3D 11 objects.
var (
	fakeBgFactoryOnce sync.Once
	fakeBgFactoryVtbl _IDXGIFactory4_Vtbl
	fakeBgFactoryHR   uintptr
	fakeBgFactoryDesc _DXGI_SWAP_CHAIN_DESC1
	fakeBgClearColor  [4]float32
)

func initFakeBgFactoryVtbl() {
	f := func() *fakeD3D11 { return theFakeD3D11 }
	fakeBgFactoryVtbl.CreateSwapChainForComposition = syscall.NewCallback(func(this *_IDXGIFactory4, device unsafe.Pointer, desc *_DXGI_SWAP_CHAIN_DESC1, output *_IDXGIOutput, out **_IDXGISwapChain) uintptr {
		// desc and out are on the caller's stack, which moves if it grows, so they come first.
		d := *desc
		if fakeBgFactoryHR != 0 {
			f().events = append(f().events, "CreateSwapChainForComposition")
			return fakeBgFactoryHR
		}
		sc := &_IDXGISwapChain{vtbl: &fake11SwapVtbl}
		*out = sc
		fakeBgFactoryDesc = d
		f().keepAlive = append(f().keepAlive, sc)
		f().events = append(f().events, "CreateSwapChainForComposition")
		return 0
	})
	fakeBgFactoryVtbl.Release = syscall.NewCallback(func(this *_IDXGIFactory4) uintptr {
		f().events = append(f().events, "factory.Release")
		return 0
	})
	fake11ContextVtbl.ClearRenderTargetView = syscall.NewCallback(func(this *_ID3D11DeviceContext, rtv *_ID3D11RenderTargetView, c *[4]float32) uintptr {
		fakeBgClearColor = *c // On the caller's stack.
		f().events = append(f().events, "Clear")
		return 0
	})
}

// newFakeSolidPainter11 returns a painter whose helper objects are fakes of the fakeD3D11.
func newFakeSolidPainter11(t *testing.T) (*dcompSolidPainter11, *fakeD3D11) {
	t.Helper()
	_, fake := newFakeGraphics11(t)
	fakeBgFactoryOnce.Do(initFakeBgFactoryVtbl)
	fakeBgFactoryHR = 0
	t.Cleanup(func() { fakeBgFactoryHR = 0 })

	p := newDCompSolidPainter11(_D3D_DRIVER_TYPE_WARP)
	p.device = &_ID3D11Device{vtbl: &fake11DeviceVtbl}
	p.context = &_ID3D11DeviceContext{vtbl: &fake11ContextVtbl}
	p.factory = &_IDXGIFactory4{vtbl: &fakeBgFactoryVtbl}
	p.query = &_ID3D11Query{vtbl: &fake11QueryVtbl}
	fake.keepAlive = append(fake.keepAlive, p.device, p.context, p.factory, p.query)
	return p, fake
}

// A color is a new 1x1 swap chain, cleared, presented once and finished by the GPU.
func TestSolidPainter11PaintsNewSwapChain(t *testing.T) {
	p, fake := newFakeSolidPainter11(t)

	sc, occluded, err := p.createPaintedSwapChain(0x11, 0x80, 0xff)
	if err != nil {
		t.Fatal(err)
	}
	if sc == nil || occluded {
		t.Errorf("createPaintedSwapChain = %p, occluded %t, want a visible swap chain", sc, occluded)
	}
	want := []string{"CreateSwapChainForComposition", "GetBuffer", "Clear", "rtv.Release", "texture.Release", "Present", "End", "Flush", "GetData"}
	if got := fake.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("painting: %q, want %q", got, want)
	}
	if want := [4]float32{float32(0x11) / 255, float32(0x80) / 255, 1, 1}; fakeBgClearColor != want {
		t.Errorf("the swap chain was cleared with %v, want %v", fakeBgClearColor, want)
	}
	wantDesc := _DXGI_SWAP_CHAIN_DESC1{
		Width:       1,
		Height:      1,
		Format:      _DXGI_FORMAT_B8G8R8A8_UNORM,
		SampleDesc:  _DXGI_SAMPLE_DESC{Count: 1},
		BufferUsage: _DXGI_USAGE_RENDER_TARGET_OUTPUT,
		BufferCount: 2,
		Scaling:     _DXGI_SCALING_STRETCH,
		SwapEffect:  _DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
		AlphaMode:   _DXGI_ALPHA_MODE_IGNORE,
	}
	if fakeBgFactoryDesc != wantDesc {
		t.Errorf("the swap chain was created with %+v, want %+v", fakeBgFactoryDesc, wantDesc)
	}
	if fake.presents[sc] != 1 {
		t.Errorf("the swap chain was presented %d times, want 1", fake.presents[sc])
	}

	// Each color has a swap chain of its own, also the same one again.
	sc2, _, err := p.createPaintedSwapChain(0x11, 0x80, 0xff)
	if err != nil {
		t.Fatal(err)
	}
	if sc2 == sc || fake.presents[sc] != 1 {
		t.Error("a swap chain was presented again for another painting")
	}
	fake.takeEvents()

	// A failure that is not the helper device's loss keeps the device.
	fakeBgFactoryHR = fakeE_FAIL
	if _, _, err := p.createPaintedSwapChain(1, 2, 3); err == nil {
		t.Error("createPaintedSwapChain succeeded, want the failure of the factory")
	}
	if got, want := fake.takeEvents(), []string{"CreateSwapChainForComposition", "GetDeviceRemovedReason"}; !slices.Equal(got, want) {
		t.Errorf("failing: %q, want %q", got, want)
	}
	if p.device == nil {
		t.Error("the helper device was discarded without being lost")
	}
	fakeBgFactoryHR = 0

	// close keeps the painted swap chains, which are the trees'.
	p.close()
	if got, want := fake.takeEvents(), []string{"query.Release", "factory.Release", "context.Release", "device.Release"}; !slices.Equal(got, want) {
		t.Errorf("close: %q, want %q", got, want)
	}
	if !p.isClosed() || p.device != nil || p.context != nil || p.factory != nil || p.query != nil {
		t.Error("close left the painter open or with helper objects")
	}
	if _, _, err := p.createPaintedSwapChain(1, 2, 3); !errors.Is(err, errDCompPainterClosed) {
		t.Errorf("createPaintedSwapChain after close = %v, want %v", err, errDCompPainterClosed)
	}
	p.close()
	if got := fake.takeEvents(); len(got) != 0 {
		t.Errorf("after close: %q, want nothing", got)
	}
}

// The helper device is not the driver's. If it is lost, its objects are discarded for the next painting
// to create new ones, and the error must not look like the loss of the driver's device.
func TestSolidPainter11DiscardsLostHelperDevice(t *testing.T) {
	const removed = 0x887A0005 // DXGI_ERROR_DEVICE_REMOVED

	p, fake := newFakeSolidPainter11(t)
	fake.getDataHR = removed
	fake.removedReasonHR = removed
	sc, _, err := p.createPaintedSwapChain(1, 2, 3)
	if err == nil || sc != nil {
		t.Fatalf("createPaintedSwapChain = %p, %v, want the loss of the helper device", sc, err)
	}
	var lost interface{ IsDeviceLost() bool }
	if errors.As(err, &lost) {
		t.Errorf("the error %v counts as the loss of the driver's device", err)
	}
	want := []string{
		"CreateSwapChainForComposition", "GetBuffer", "Clear", "rtv.Release", "texture.Release", "Present", "End", "Flush", "GetData",
		"swapChain.Release", "GetDeviceRemovedReason", "query.Release", "factory.Release", "context.Release", "device.Release",
	}
	if got := fake.takeEvents(); !slices.Equal(got, want) {
		t.Errorf("losing the device: %q, want %q", got, want)
	}
	if p.device != nil || p.context != nil || p.factory != nil || p.query != nil || p.isClosed() {
		t.Error("the lost helper objects were kept, or the painter closed")
	}
}

// A GPU that does not finish is not waited for forever: the helper device is given up.
func TestSolidPainter11GivesUpOnStalledGPU(t *testing.T) {
	limit := dcompPaintWaitLimit
	dcompPaintWaitLimit = 20 * time.Millisecond
	defer func() { dcompPaintWaitLimit = limit }()

	p, fake := newFakeSolidPainter11(t)
	fake.getDataHR = 1 // S_FALSE: not finished yet
	sc, _, err := p.createPaintedSwapChain(1, 2, 3)
	if err == nil || sc != nil {
		t.Fatalf("createPaintedSwapChain = %p, %v, want a timeout", sc, err)
	}
	events := fake.takeEvents()
	if i := slices.Index(events, "swapChain.Release"); i < 0 || !slices.Equal(events[i:], []string{"swapChain.Release", "query.Release", "factory.Release", "context.Release", "device.Release"}) {
		t.Errorf("giving up: %q, want the swap chain and the helper objects released last", events)
	}
	if p.device != nil {
		t.Error("the helper device was kept after a timeout")
	}
}

// paintedColor returns the color, as red, green, blue and alpha, of the frame that p presented to sc.
func paintedColor(t *testing.T, p *dcompSolidPainter11, sc *_IDXGISwapChain) [4]uint8 {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.device == nil || p.context == nil {
		t.Fatal("the painter has no helper device")
	}

	// Buffer 0 is the one to draw to next. The presented frame is in buffer 1, which a sequential swap
	// chain lets read.
	buf, err := sc.GetBuffer(1, &_IID_ID3D11Texture2D)
	if err != nil {
		t.Fatal(err)
	}
	frame := (*_ID3D11Texture2D)(buf)
	defer frame.Release()

	staging, err := p.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:          1,
		Height:         1,
		MipLevels:      1,
		ArraySize:      1,
		Format:         _DXGI_FORMAT_B8G8R8A8_UNORM,
		SampleDesc:     _DXGI_SAMPLE_DESC{Count: 1},
		Usage:          _D3D11_USAGE_STAGING,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Release()

	p.context.CopySubresourceRegion(unsafe.Pointer(staging), 0, 0, 0, 0, unsafe.Pointer(frame), 0, nil)
	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := p.context.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		t.Fatal(err)
	}
	bgra := *(*[4]uint8)(mapped.pData)
	p.context.Unmap(unsafe.Pointer(staging), 0)
	return [4]uint8{bgra[2], bgra[1], bgra[0], bgra[3]}
}

// The backgrounds must work with the real Direct3D and DirectComposition, for both drivers: painted by a
// device of their own, shown by a tree in a window without a redirection surface, replaced and removed
// across the host's commits and the frames' commits, and released by Close. GGFX_DIRECTX=warp runs it
// without a GPU.
func TestUnderlayBackgroundWithRealDevice(t *testing.T) {
	// The compositor makes only a few frames per second while a remote session is disconnected.
	limit := commitWaitLimit
	commitWaitLimit = 10 * time.Second
	defer func() { commitWaitLimit = limit }()

	for _, version := range []string{"11", "12"} {
		t.Run("Direct3D"+version, func(t *testing.T) {
			// A window belongs to the thread that made it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			t.Setenv("GGFX_DIRECTX", os.Getenv("GGFX_DIRECTX")+",version="+version)
			g, err := NewGraphics()
			if err != nil {
				skipDX12(t, "no Direct3D %s device: %v", version, err)
			}
			closeGraphics := g.(interface{ Close() error }).Close
			defer func() {
				if err := closeGraphics(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if err := g.Initialize(); err != nil {
				t.Fatal(err)
			}
			if !g.(interface{ SupportsDirectComposition() bool }).SupportsDirectComposition() {
				skipDX12(t, "DirectComposition is not available")
			}

			surface, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
				Kind: graphicsdriver.SurfaceKindHWND,
				HWND: graphicsdriver.HWND(newTestCompositionWindow(t)),
			})
			if err != nil {
				t.Fatal(err)
			}

			var h *compositionHost
			var painter *dcompSolidPainter11
			switch s := surface.(type) {
			case *surface11:
				h, painter = &s.compositionHost, s.graphics.bgPainter.(*dcompSolidPainter11)
			case *surface12:
				h, painter = &s.compositionHost, s.graphics.bgPainter.(*dcompSolidPainter11)
			}
			tree := h.tree
			if tree == nil {
				t.Fatal("the surface of a window without a redirection surface has no DirectComposition tree")
			}
			wantType := _D3D_DRIVER_TYPE_HARDWARE
			if slices.Contains(strings.Split(os.Getenv("GGFX_DIRECTX"), ","), "warp") {
				wantType = _D3D_DRIVER_TYPE_WARP
			}
			if painter.driverType != wantType {
				t.Errorf("the painter's driver type is %d, want %d", painter.driverType, wantType)
			}
			if painter.device != nil {
				t.Error("the painter created its device before any background was asked for")
			}

			d := surface.(graphicsdriver.DCompSurface)
			bg := surface.(graphicsdriver.DCompBackgroundSurface)
			set := func(visual uintptr, c color.Color) {
				t.Helper()
				if err := bg.SetUnderlayVisualBackground(visual, c); err != nil {
					t.Fatal(err)
				}
			}
			commit := func() {
				t.Helper()
				if err := d.CommitDComp(); err != nil {
					t.Fatal(err)
				}
			}
			// entry returns the underlay of visual. The test is the only one to use the tree.
			entry := func(visual uintptr) underlayEntry {
				t.Helper()
				i := tree.findUnderlay(visual)
				if i < 0 {
					t.Fatal("the tree does not know the visual")
				}
				return tree.underlays[i]
			}
			// check checks that visual shows a swap chain painted in the color (r, g, b), and returns it.
			check := func(what string, visual uintptr, r, g, b uint8) *_IDXGISwapChain {
				t.Helper()
				e := entry(visual)
				if !e.hasBg || e.bgVisual == nil || e.bgSwapChain == nil || e.bgRGB != [3]uint8{r, g, b} {
					t.Fatalf("%s: the underlay's background is %+v, want one in #%02x%02x%02x", what, e, r, g, b)
				}
				if e.bgDirty {
					// Without a visible display, as in a locked session, the present shows nothing, and
					// the frame is not where paintedColor reads it.
					t.Logf("%s: the present was occluded", what)
					return e.bgSwapChain
				}
				if got := paintedColor(t, painter, e.bgSwapChain); got[0] != r || got[1] != g || got[2] != b {
					t.Errorf("%s: the swap chain is painted in %v, want #%02x%02x%02x", what, got, r, g, b)
				}
				return e.bgSwapChain
			}
			// frame draws and presents a frame as the drivers do.
			frame := func(newScreen bool) {
				t.Helper()
				if err := g.Begin(); err != nil {
					t.Fatal(err)
				}
				if newScreen {
					if _, err := surface.NewScreenImage(320, 240); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				switch g := g.(type) {
				case *graphics11:
					err = g.beginSurfaceDraw(surface.(*surface11))
				case *graphics12:
					err = g.beginSurfaceDraw(surface.(*surface12))
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := g.End(graphicsdriver.FlushModePresent); err != nil {
					t.Fatal(err)
				}
			}

			// A background before the bounds, and before the surface has a screen.
			visual, err := d.CreateUnderlayVisual()
			if err != nil {
				t.Fatal(err)
			}
			set(visual, bgRed)
			red := check("before the bounds", visual, 0xff, 0, 0)
			commit()
			if err := d.SetUnderlayVisualBounds(visual, image.Rect(10, 20, 110, 220), image.Rectangle{}, true); err != nil {
				t.Fatal(err)
			}
			commit()

			// The same color keeps its swap chain. Another one gets a new one, and the replaced one
			// lives until the commit.
			if !entry(visual).bgDirty {
				set(visual, color.NRGBA{R: 0xff, A: 0xff})
				if got := entry(visual).bgSwapChain; got != red {
					t.Error("the same color was painted to another swap chain")
				}
			}
			set(visual, bgGreen)
			if green := check("another color", visual, 0, 0xff, 0); green == red {
				t.Error("another color was painted to the swap chain that the window shows")
			}
			if len(tree.retiredBg) != 1 || tree.retiredBg[0] != red {
				t.Errorf("%d swap chains wait for the commit, want the replaced one", len(tree.retiredBg))
			}
			commit()
			if len(tree.retiredBg) != 0 {
				t.Errorf("%d swap chains are left after the commit", len(tree.retiredBg))
			}

			// A translucent color is opaque, as on black.
			set(visual, color.NRGBA{R: 0xff, B: 0xff, A: 0x80})
			check("a translucent color", visual, 0x80, 0, 0x80)

			// The first frame's commit shows the screen, and releases the replaced swap chain as the
			// host's commit does.
			if len(tree.retiredBg) != 1 {
				t.Errorf("%d swap chains wait for the frame's commit, want 1", len(tree.retiredBg))
			}
			frame(true)
			if len(tree.retiredBg) != 0 {
				t.Errorf("%d swap chains are left after the first frame", len(tree.retiredBg))
			}
			frame(false)

			// In a hook of SyncNextPresent, the color and the bounds change with the frame.
			g.(graphicsdriver.MainThreadRunner).SetMainThreadRunner(func(f func()) { f() })
			ran := 0
			if !surface.(graphicsdriver.UnderlaySurface).SyncNextPresent(func() {
				ran++
				set(visual, bgBlue)
				if err := d.SetUnderlayVisualBounds(visual, image.Rect(0, 0, 320, 240), image.Rect(40, 30, 200, 100), true); err != nil {
					t.Error(err)
				}
				commit()
				if len(tree.retiredBg) != 1 {
					t.Errorf("%d swap chains wait for the frame's commit in the hook, want 1", len(tree.retiredBg))
				}
			}) {
				t.Fatal("SyncNextPresent = false, want true")
			}
			frame(false)
			if ran != 1 {
				t.Fatalf("the hook ran %d times, want 1", ran)
			}
			check("in a hook", visual, 0, 0, 0xff)
			if len(tree.retiredBg) != 0 {
				t.Errorf("%d swap chains are left after the frame with the hook", len(tree.retiredBg))
			}
			if got, want := entry(visual).visRect, (underlayVisRect{true, 40, 30, 160, 70}); got != want {
				t.Errorf("the underlay shows in %+v, want %+v", got, want)
			}

			// Hiding, showing and removing the background, and setting it again.
			for _, visible := range []bool{false, true} {
				if err := d.SetUnderlayVisualBounds(visual, image.Rect(0, 0, 320, 240), image.Rectangle{}, visible); err != nil {
					t.Fatal(err)
				}
				commit()
			}
			set(visual, nil)
			set(visual, nil)
			if e := entry(visual); e.hasBg || e.bgVisual != nil || e.bgSwapChain != nil || len(tree.retiredBg) != 1 {
				t.Errorf("after the removal, the underlay's background is %+v, and %d swap chains wait for the commit", e, len(tree.retiredBg))
			}
			commit()
			set(visual, bgBlue)
			check("after the removal", visual, 0, 0, 0xff)
			commit()

			// A second underlay with a background of its own, removed with it.
			second, err := d.CreateUnderlayVisual()
			if err != nil {
				t.Fatal(err)
			}
			if err := d.SetUnderlayVisualBounds(second, image.Rect(50, 50, 150, 150), image.Rectangle{}, true); err != nil {
				t.Fatal(err)
			}
			set(second, color.White)
			check("a second underlay", second, 0xff, 0xff, 0xff)
			check("the first underlay", visual, 0, 0, 0xff)
			commit()
			d.RemoveUnderlayVisual(second)
			if err := bg.SetUnderlayVisualBackground(second, bgRed); err == nil || errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("SetUnderlayVisualBackground of a removed visual = %v, want an error other than ErrUnsupported", err)
			}
			if len(tree.retiredBg) != 1 || len(tree.underlays) != 1 {
				t.Errorf("after the removal of the second underlay: %d underlays and %d swap chains to release, want 1 and 1", len(tree.underlays), len(tree.retiredBg))
			}
			commit()
			frame(false)
			if len(tree.retiredBg) != 0 {
				t.Errorf("%d swap chains are left after the commit", len(tree.retiredBg))
			}

			// Close releases the tree with the background that is left, and closes the painter.
			if err := closeGraphics(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if !painter.isClosed() || painter.device != nil {
				t.Error("Close left the painter open")
			}
			if d.DCompDevice() != 0 || len(tree.underlays) != 0 || len(tree.retiredBg) != 0 {
				t.Error("Close left the DirectComposition tree")
			}
			if err := bg.SetUnderlayVisualBackground(visual, bgRed); err == nil {
				t.Error("SetUnderlayVisualBackground succeeded after Close")
			}
			if err := bg.SetUnderlayVisualBackground(visual, nil); err != nil {
				t.Errorf("removing a background after Close: %v", err)
			}
			surface.Dispose()
		})
	}
}
