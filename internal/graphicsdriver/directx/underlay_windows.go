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
	"time"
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

	// batch is set while a present runs the hooks of SyncNextPresent. The host's commits do nothing
	// meanwhile, as the driver commits what the hooks changed together with the frame.
	batch bool

	// awaiting reports whether waitForCommit has not waited yet for the last commit that showed a
	// frame, made at committed. The compositor's last frame was at committedAfter before it, or that
	// is 0 if unknown. stats is what the compositor last told. Only the rendering thread uses them.
	awaiting       bool
	committed      time.Time
	committedAfter int64
	stats          _DCOMPOSITION_FRAME_STATISTICS

	// stalled is set once waitForCommit gave up, until the compositor processes a commit promptly (see
	// compositorStalled). committedAt is when the last commit that showed a frame was made, and
	// pendingSince the first one after the compositor's last frame then, which was at pendingAfter, in
	// the compositor's time, or 0 if unknown. Only the rendering thread uses them.
	stalled      bool
	committedAt  int64
	pendingSince int64
	pendingAfter int64

	// swapChain is the swap chain that presents to the content visual, once there is one. Only the
	// rendering thread uses it.
	swapChain *swapChain

	// commitFailures counts the driver's commits that failed since the last one that succeeded. Only
	// the rendering thread uses it.
	commitFailures int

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
	t.batch = false
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	if err := t.content.SetContent(unsafe.Pointer(swapChain)); err != nil {
		return err
	}
	if err := t.commitFrameLocked(); err != nil {
		return errors.Join(err, t.content.SetContent(unsafe.Pointer(previous)))
	}
	return nil
}

// commitFrame is commit for the next waitForCommit to wait for. The caller has presented a frame to
// the shown swap chain: after a commit that changes nothing on the screen, the compositor might not
// make a frame to wait for.
func (t *dcompTree) commitFrame() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.batch = false
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	return t.commitFrameLocked()
}

func (t *dcompTree) commitFrameLocked() error {
	after, at := t.lastFrameTime(t.device), int64(0)
	if after != 0 {
		at = t.stats.currentTime
	}
	if err := t.device.Commit(); err != nil {
		return err
	}
	t.awaiting, t.committed, t.committedAfter = true, dcompNow(), after
	t.committedAt = at
	if t.stalled && t.promptFrame(after) {
		// compositorStalled might never see this frame: with an app that draws at the pace of the
		// display, the compositor may make each of its frames between the wait and the commit.
		t.stalled = false
	}
	if at == 0 || t.pendingSince == 0 || after > t.pendingAfter {
		t.pendingSince, t.pendingAfter = at, after
	}
	return nil
}

// lastFrameTime returns the time of the compositor's last frame, or 0 if it does not tell.
func (t *dcompTree) lastFrameTime(d *_IDCompositionDevice) int64 {
	if err := d.GetFrameStatistics(&t.stats); err != nil {
		return 0
	}
	return t.stats.lastFrameTime
}

// commit commits the tree for the driver, including what a batch changed, which it ends.
func (t *dcompTree) commit() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.batch = false
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	return t.device.Commit()
}

// maxSilentCommitFailures is the number of successive failed commits that the presents do not report. The
// window keeps showing what it did, and the next present tries again.
const maxSilentCommitFailures = 2

// commitResult counts err, the result of one of the driver's commits, and returns the error that the
// present must report. A lost device is reported at once, as trying again does not help.
func (t *dcompTree) commitResult(err error) error {
	if err == nil {
		t.commitFailures = 0
		return nil
	}
	var lost interface{ IsDeviceLost() bool }
	if errors.As(err, &lost) && lost.IsDeviceLost() {
		return err
	}
	if t.commitFailures < maxSilentCommitFailures {
		t.commitFailures++
		return nil
	}
	return err
}

// beginBatch holds back the host's commits until the driver's next setSwapChain or commit.
func (t *dcompTree) beginBatch() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.batch = true
}

// commitWaitLimit is how long after a commit waitForCommit gives up. It is longer than a frame of any
// usual display. Tests change it.
var commitWaitLimit = promptInterval

const (
	// promptInterval is how far apart two of the compositor's frames may be, with a commit to process
	// between them, for it not to count as stalled any more. It is what a wait gives up after, as the
	// question is whether one would. It is longer than two frames of any usual display.
	promptInterval = 100 * time.Millisecond

	// promptCommit is how long after a commit the time of the next frame may be for the same, however
	// long ago the frame before is, as the compositor makes none if there is nothing to do. It is at
	// most half of promptInterval: a slow compositor might just happen to make its frame then.
	promptCommit = 50 * time.Millisecond

	// processedCommit is how long after a commit a frame's time must be for the frame to surely have it.
	// The compositor tells the time at which the display is to show the frame, which it makes up to a
	// frame of the display earlier, so this is longer than one of any usual display. It is not more than
	// promptCommit, so that a commit with a frame after it is one or the other.
	processedCommit = 50 * time.Millisecond
)

// dcompNow and dcompSleep are the clock of waitForCommit. Tests change them.
var (
	dcompNow   = time.Now
	dcompSleep = time.Sleep
)

// waitForCommit waits until the compositor has processed the last commit that showed a frame, and
// reports whether it has. It gives up commitWaitLimit after the commit, as the compositor might make no
// frames, such as while the display is off, or only a few per second, as while a remote session is
// disconnected. It then does not wait again until the compositor is prompt, for the frames not to take
// that long each.
//
// WaitForCommitCompletion has no time limit, and as long as it waits, it blocks the calls of all
// threads into the device, so that waiting on another thread would not help. It is therefore only
// called once the compositor has made a frame since the commit. Then it mostly returns at once, and
// otherwise after the next frame. What is left is that it never returns if the compositor stalls
// between that frame and the next one, and the last commit was too late for the former.
//
// It does not hold mu meanwhile. Only the rendering thread, which also releases the tree, may call it. If
// the wait fails, so does the next commit, which reports it.
func (t *dcompTree) waitForCommit() bool {
	t.mu.Lock()
	d := t.device
	t.mu.Unlock()
	if d == nil || t.compositorStalled() {
		return false
	}
	if !t.awaiting {
		return true
	}
	t.awaiting = false
	if t.stalled {
		return true // compositorStalled has seen that it is processed.
	}
	if dcompNow().Sub(t.committed) >= commitWaitLimit {
		// A frame since then has the commit. Do not wait for it: the host might have committed
		// since, and the compositor stalled.
		if last := t.lastFrameTime(d); last != 0 && t.committedAfter != 0 && last != t.committedAfter {
			return true
		}
	}
	for dcompNow().Sub(t.committed) < commitWaitLimit {
		last := t.lastFrameTime(d)
		if t.committedAfter == 0 {
			t.committedAfter = last
		}
		if last != 0 && last != t.committedAfter {
			return d.WaitForCommitCompletion() == nil
		}
		dcompSleep(time.Millisecond)
	}
	t.stalled = true
	return false
}

// compositorStalled reports whether waitForCommit gave up, and the frames must still do without waiting
// for the compositor. A compositor that does not tell counts as stalled. Only the rendering thread may
// call it.
//
// A single frame does not end the stall: a slow compositor makes one now and then, and each would have
// the next wait give up again. What does is a prompt one (see promptFrame). As that compares the
// compositor's own times, it does not matter how often this is called. A frame's time can be later than
// a commit made after it, so the frames that the compositor told of at the commit do not count.
//
// If the frames with hooks are far apart, and the compositor also makes frames for other windows, the
// last frame can be long after that commit even so. As it surely has the last commit then, the next
// frame does not need to wait, and is not treated as stalled.
func (t *dcompTree) compositorStalled() bool {
	if !t.stalled || t.device == nil {
		return false
	}
	last := t.lastFrameTime(t.device)
	if last == 0 || t.committedAt == 0 {
		return true
	}
	if t.promptFrame(last) {
		t.stalled = false
		return false
	}
	return last <= t.committedAfter || last-t.committedAt < t.ticks(processedCommit)
}

// promptFrame reports whether the compositor's last frame, at last, was soon after the frame before the
// first commit that it had not processed yet, or soon after that commit. The former tells how far apart
// its frames are, and is what counts for an app that keeps drawing.
func (t *dcompTree) promptFrame(last int64) bool {
	if t.pendingSince == 0 || last <= t.pendingAfter {
		return false
	}
	return last-t.pendingAfter <= t.ticks(promptInterval) || last-t.pendingSince <= t.ticks(promptCommit)
}

// ticks returns d in the unit of the compositor's times. t.stats must be filled.
func (t *dcompTree) ticks(d time.Duration) int64 {
	return int64(d) * t.stats.timeFrequency / int64(time.Second)
}

// syncHooks holds the hooks registered with SyncNextPresent until the present that runs them.
type syncHooks struct {
	mu sync.Mutex

	// runOnMainThread runs a function on the main thread and returns after it ran. It is nil if the
	// host has no such function, and then no hook is accepted.
	runOnMainThread func(func())

	// queued are the hooks in the order of their registration.
	queued []syncHook

	// presenting are the hooks that the present in progress has not run yet. A hook registered
	// while it runs them is for the next present. Only the rendering thread uses it.
	presenting []syncHook

	// late holds the trees whose next present shows a frame that the visual might show before a hook
	// registered now has run: its first draw went to the shown swap chain.
	late map[*dcompTree]struct{}

	// retry are the swap chains whose last commit failed, for the next present to try again even if it
	// does not present them. retrying are those that the present in progress has not tried yet. Only
	// the rendering thread uses them.
	retry, retrying []*swapChain
}

type syncHook struct {
	tree *dcompTree
	fn   func()
}

func (h *syncHooks) setRunner(run func(func())) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runOnMainThread = run
}

func (h *syncHooks) add(tree *dcompTree, fn func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runOnMainThread == nil {
		return false
	}
	if _, late := h.late[tree]; late {
		return false
	}
	h.queued = append(h.queued, syncHook{tree: tree, fn: fn})
	return true
}

// queuedFor reports whether the next present runs a hook for tree.
func (h *syncHooks) queuedFor(tree *dcompTree) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.ContainsFunc(h.queued, func(s syncHook) bool { return s.tree == tree })
}

// beginFrame starts a frame on tree's screen. If it has no hook yet, it is drawn to the shown swap chain,
// so that no hook is accepted for it any more. Checking for hooks and refusing further ones is one step:
// a hook registered meanwhile either has the frame drawn to another swap chain or is refused.
func (h *syncHooks) beginFrame(tree *dcompTree) {
	if tree == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setLateLocked(tree, !slices.ContainsFunc(h.queued, func(s syncHook) bool { return s.tree == tree }))
}

// frameBegun tells whether the frame that beginFrame started is in the swap chain that tree's visual
// shows. Otherwise further hooks are accepted, as the frame shows only with the commit after them.
func (h *syncHooks) frameBegun(tree *dcompTree, shown bool) {
	if tree == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setLateLocked(tree, shown)
}

func (h *syncHooks) setLateLocked(tree *dcompTree, late bool) {
	if !late {
		delete(h.late, tree)
		return
	}
	if h.late == nil {
		h.late = map[*dcompTree]struct{}{}
	}
	h.late[tree] = struct{}{}
}

// drop discards the hooks for tree, whose surface is disposed.
func (h *syncHooks) drop(tree *dcompTree) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queued = slices.DeleteFunc(h.queued, func(s syncHook) bool { return s.tree == tree })
	delete(h.late, tree)
}

// forget makes the presents not try s's failed commit again, as it is tried now or s changes.
func (h *syncHooks) forget(s *swapChain) {
	is := func(r *swapChain) bool { return r == s }
	h.retry = slices.DeleteFunc(h.retry, is)
	h.retrying = slices.DeleteFunc(h.retrying, is)
}

func (h *syncHooks) beginPresent() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.presenting = append(h.presenting, h.queued...)
	clear(h.queued)
	h.queued = h.queued[:0]
	clear(h.late)
	h.retrying = append(h.retrying, h.retry...)
	clear(h.retry)
	h.retry = h.retry[:0]
}

func (h *syncHooks) presentingFor(tree *dcompTree) bool {
	return tree != nil && slices.ContainsFunc(h.presenting, func(s syncHook) bool { return s.tree == tree })
}

// run runs the hooks of the present in progress for tree on the main thread, and leaves tree's batch
// open: the caller must call tree's setSwapChain or commit. The hooks call into the tree, so neither
// its lock nor h's is held meanwhile.
func (h *syncHooks) run(tree *dcompTree) {
	var fns []func()
	h.presenting = slices.DeleteFunc(h.presenting, func(s syncHook) bool {
		if s.tree != tree {
			return false
		}
		fns = append(fns, s.fn)
		return true
	})
	h.mu.Lock()
	runOnMainThread := h.runOnMainThread
	h.mu.Unlock()

	tree.beginBatch()
	if runOnMainThread == nil {
		return
	}
	runOnMainThread(func() {
		for _, fn := range fns {
			fn()
		}
	})
}

// endPresent runs the hooks that the present has not run, those of the surfaces that were not drawn
// or whose frame failed before its present, and commits what they changed. It also tries the failed
// commits of the earlier presents again that the present has not.
func (h *syncHooks) endPresent() error {
	var errs []error
	for len(h.presenting) > 0 {
		tree := h.presenting[0].tree
		h.run(tree)
		var err error
		if s := tree.swapChain; s != nil && (!s.attachPending || s.attachReady) {
			s.commitPending = true
			err = s.commitComposition()
		} else {
			err = tree.commitResult(tree.commit())
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	for len(h.retrying) > 0 {
		if err := h.retrying[0].commitComposition(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
	tree  *dcompTree
	hooks *syncHooks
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

// SyncNextPresent implements graphicsdriver.UnderlaySurface. It refuses the hook if the next present
// shows a frame that has started in the shown swap chain already (see syncHooks.late). Presenting and
// committing the DirectComposition tree are separate transactions, so a frame with a hook is drawn to a
// swap chain that no visual shows. The commit that shows it also shows what the hook changed in the tree
// (see graphicsInfra.present).
func (h *compositionHost) SyncNextPresent(fn func()) bool {
	if fn == nil || !h.SupportsUnderlay() {
		return false
	}
	return h.hooks.add(h.tree, fn)
}

// releaseTree releases the tree and drops its hooks.
func (h *compositionHost) releaseTree() {
	if h.tree == nil {
		return
	}
	h.hooks.drop(h.tree)
	h.tree.release()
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

// CommitDComp implements graphicsdriver.DCompSurface. In a hook of SyncNextPresent, it leaves the
// commit to the driver, which reports a failure as the present's.
func (h *compositionHost) CommitDComp() error {
	if h.tree == nil {
		return errNoDComp
	}
	t := h.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return errors.New("directx: the DirectComposition tree is released")
	}
	if t.batch {
		return nil
	}
	return t.device.Commit()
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
