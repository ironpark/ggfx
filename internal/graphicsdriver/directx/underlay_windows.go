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
//	    ├── underlays[0..N]  native child views, such as WebView2, below the swap chain, each
//	    │                    right above its opaque background, if it has one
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
	underlays []underlayEntry

	// nextGen is the gen of the underlay created last.
	nextGen uint64

	// retiredBg are the swap chains of the backgrounds that were replaced or removed since the last
	// commit that succeeded. The window might show them until the next one does, which releases them.
	retiredBg []*_IDXGISwapChain

	// pendingBgRemoval holds background visuals whose RemoveVisual failed during RemoveUnderlayVisual.
	// Detachment is retried before every subsequent commit so neither visual nor swap chain is lost.
	pendingBgRemoval []pendingBgVisual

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

// pendingBgVisual holds a background visual and its swap chain when RemoveVisual failed during
// RemoveUnderlayVisual, keeping ownership until detachment succeeds on a retry or tree release.
type pendingBgVisual struct {
	visual    *_IDCompositionVisual
	swapChain *_IDXGISwapChain
}

// release removes the underlays the host left, with their backgrounds, and releases the whole tree. It
// may be called again. It only releases references: the painter of the backgrounds might be closed
// already.
func (t *dcompTree) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	hadBg := len(t.retiredBg) > 0 || len(t.pendingBgRemoval) > 0
	for _, u := range t.underlays {
		if u.bgVisual != nil {
			hadBg = true
			if t.root != nil {
				_ = t.root.RemoveVisual(u.bgVisual)
			}
			_ = u.bgVisual.SetContent(nil)
			u.bgVisual.Release()
		}
		if u.bgSwapChain != nil {
			hadBg = true
			t.retiredBg = append(t.retiredBg, u.bgSwapChain)
		}
		if t.root != nil {
			_ = t.root.RemoveVisual(u.visual)
		}
		u.visual.Release()
	}
	t.underlays = nil
	for _, p := range t.pendingBgRemoval {
		if t.root != nil {
			_ = t.root.RemoveVisual(p.visual)
		}
		_ = p.visual.SetContent(nil)
		p.visual.Release()
		t.retiredBg = append(t.retiredBg, p.swapChain)
	}
	t.pendingBgRemoval = nil
	if hadBg && t.device != nil {
		// Detach the root and attempt a final Commit so the compositor releases its references
		// to the background swap chains before we release them (matching Zig DCompTree.deinit).
		if t.target != nil {
			_ = t.target.SetRoot(nil)
		}
		_ = t.device.Commit()
	}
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
	// The backgrounds' swap chains go last, once nothing of the tree is left to show them.
	t.drainRetiredBgLocked()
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
	t.retryPendingBgRemovalLocked()
	after, at := t.lastFrameTime(t.device), int64(0)
	if after != 0 {
		at = t.stats.currentTime
	}
	if err := t.device.Commit(); err != nil {
		return err
	}
	t.drainRetiredBgLocked()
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
	return t.commitLocked()
}

// commitLocked commits the tree and, if that succeeds, releases the backgrounds' swap chains that the
// window showed until now at most. After a failure they stay for the next commit, as the window might
// still show them.
func (t *dcompTree) commitLocked() error {
	t.retryPendingBgRemovalLocked()
	if err := t.device.Commit(); err != nil {
		return err
	}
	t.drainRetiredBgLocked()
	return nil
}

// retryPendingBgRemovalLocked retries detaching background visuals whose RemoveVisual failed
// during RemoveUnderlayVisual. Only once detachment succeeds is the visual cleared/released and
// its swap chain moved to retiredBg for post-commit release.
func (t *dcompTree) retryPendingBgRemovalLocked() {
	if len(t.pendingBgRemoval) == 0 || t.root == nil {
		return
	}
	kept := t.pendingBgRemoval[:0]
	for _, p := range t.pendingBgRemoval {
		if err := t.root.RemoveVisual(p.visual); err != nil {
			kept = append(kept, p)
			continue
		}
		_ = p.visual.SetContent(nil)
		p.visual.Release()
		t.retiredBg = append(t.retiredBg, p.swapChain)
	}
	clear(t.pendingBgRemoval[len(kept):])
	t.pendingBgRemoval = kept
}

// drainRetiredBgLocked releases the swap chains of the replaced and removed backgrounds.
func (t *dcompTree) drainRetiredBgLocked() {
	for i, sc := range t.retiredBg {
		sc.Release()
		t.retiredBg[i] = nil
	}
	t.retiredBg = t.retiredBg[:0]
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

// underlayEntry is an underlay visual of the host and the opaque background behind it, if any.
type underlayEntry struct {
	visual *_IDCompositionVisual

	// gen tells the underlay from a later one whose visual happens to have the same address, for a
	// call that does not hold the tree's lock all the way.
	gen uint64

	// bgVisual shows bgSwapChain, a 1x1 swap chain of the color bgRGB, scaled to the part of the
	// window that visual shows in. It is right below visual in the tree. Both are nil unless hasBg.
	bgVisual    *_IDCompositionVisual
	bgSwapChain *_IDXGISwapChain
	hasBg       bool
	bgRGB       [3]uint8

	// bgDirty reports that the present of bgSwapChain did not show its color, so that the same color
	// must be painted again.
	bgDirty bool

	// hasBounds reports whether SetUnderlayVisualBounds has placed the underlay. bounds, clip and
	// visible are what it was last called with, and visRect what the underlay shows of the window then.
	hasBounds bool
	bounds    image.Rectangle
	clip      image.Rectangle
	visible   bool
	visRect   underlayVisRect
}

// placement returns where the underlay was last placed.
func (u *underlayEntry) placement() underlayPlacement {
	return newUnderlayPlacement(u.hasBounds, u.bounds, u.clip, u.visible)
}

func (t *dcompTree) findUnderlay(visual uintptr) int {
	if visual == 0 {
		return -1
	}
	return slices.IndexFunc(t.underlays, func(u underlayEntry) bool {
		return uintptr(unsafe.Pointer(u.visual)) == visual
	})
}

// compositionHost gives a surface presented through a dcompTree the underlay capabilities
// (graphicsdriver.UnderlaySurface, graphicsdriver.DCompSurface and
// graphicsdriver.DCompBackgroundSurface). On a surface bound directly to its window, tree is nil and
// the capabilities report unsupported.
type compositionHost struct {
	tree  *dcompTree
	hooks *syncHooks

	// painter paints the underlays' backgrounds. It is the driver's, which closes it.
	painter dcompSolidPainter

	// liveTrees are the trees of the driver's surfaces, tree among them until it is released. It is
	// nil in tests without a driver.
	liveTrees *dcompTreeSet
}

var (
	// errNoDComp is returned on a surface that is bound directly to its window, or whose tree is
	// released.
	errNoDComp = fmt.Errorf("directx: the surface is not presented through DirectComposition: %w", errors.ErrUnsupported)

	// errUnknownUnderlay is returned for a visual that CreateUnderlayVisual has not returned, or that is
	// removed. Unlike errNoDComp, it is not errors.ErrUnsupported.
	errUnknownUnderlay = errors.New("directx: unknown DirectComposition underlay visual")
)

// dcompTreeSet holds the trees of a driver's surfaces from their creation, whether or not the
// surfaces have a screen image yet, for the driver's Close to release those that are left. The
// surfaces are created and disposed on other threads than Close might run on, so mu guards it. mu is
// not held while a tree is released.
type dcompTreeSet struct {
	mu     sync.Mutex
	closed bool
	trees  []*dcompTree
}

// add records tree, which may be nil, and reports whether the set is still open. If it is not, the
// caller must release tree.
func (s *dcompTreeSet) add(tree *dcompTree) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if tree != nil {
		s.trees = append(s.trees, tree)
	}
	return true
}

// remove forgets tree, which its surface releases.
func (s *dcompTreeSet) remove(tree *dcompTree) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trees = slices.DeleteFunc(s.trees, func(t *dcompTree) bool { return t == tree })
}

// close releases the trees that are left and drops their hooks, if hooks is not nil. No tree is
// added afterwards. It may be called again.
func (s *dcompTreeSet) close(hooks *syncHooks) {
	s.mu.Lock()
	trees := s.trees
	s.trees = nil
	s.closed = true
	s.mu.Unlock()
	for _, t := range trees {
		if hooks != nil {
			hooks.drop(t)
		}
		t.release()
	}
}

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

// releaseTree releases the tree and drops its hooks. It may be called again, also after the driver's
// Close has released the tree.
func (h *compositionHost) releaseTree() {
	if h.tree == nil {
		return
	}
	h.hooks.drop(h.tree)
	if h.liveTrees != nil {
		h.liveTrees.remove(h.tree)
	}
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
	t.nextGen++
	t.underlays = append(t.underlays, underlayEntry{visual: v, gen: t.nextGen})
	return uintptr(unsafe.Pointer(v)), nil
}

// SetUnderlayVisualBounds implements graphicsdriver.DCompSurface. bounds is where the visual's
// origin and size go in the window, in pixels; clip, when not empty, is the part of the window it
// shows in. The visual's background, if any, covers the same part. The change shows with the host's
// next commit.
//
// If it fails, the visual and its background are placed as before, for a later commit not to show
// one without the other.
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
		return errUnknownUnderlay
	}
	u := &t.underlays[i]
	prev, next := u.placement(), newUnderlayPlacement(true, bounds, clip, visible)
	if err := next.applyToHost(u.visual); err != nil {
		return errors.Join(err, prev.applyToHost(u.visual))
	}
	if u.bgVisual != nil {
		if err := next.applyToBackground(u.bgVisual); err != nil {
			return errors.Join(err, prev.applyToBackground(u.bgVisual), prev.applyToHost(u.visual))
		}
	}
	u.hasBounds, u.bounds, u.clip, u.visible, u.visRect = true, bounds, clip, visible, next.geom.vis
	return nil
}

// SetUnderlayVisualBackground implements graphicsdriver.DCompBackgroundSurface. It shows the opaque
// color c right behind visual, wherever SetUnderlayVisualBounds lets visual show, or removes that
// background if c is nil. The change shows with the host's next commit, or, in a hook of
// SyncNextPresent, with the frame.
//
// A color is a 1x1 swap chain that a visual of its own scales up. What a swap chain shows changes
// with its presents, not with the commits of the tree, so a swap chain is never painted again once a
// visual shows it: each new color is a new swap chain, painted and presented before the visual gets
// it. The one it replaces is released after the next commit that succeeds (see dcompTree.retiredBg).
//
// Painting creates objects and waits for the GPU, which must not hold up the rendering thread's
// commits, so the tree's lock is not held meanwhile.
func (h *compositionHost) SetUnderlayVisualBackground(visual uintptr, c color.Color) error {
	// c.RGBA is the caller's code, so it runs before any lock is taken.
	var rgb [3]uint8
	if c != nil {
		r, g, b, _ := c.RGBA()
		rgb = [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)}
	}
	if h.tree == nil {
		return errNoDComp
	}
	t := h.tree
	if c == nil {
		return t.removeUnderlayBackground(visual)
	}

	// Check the visual, and whether it shows the color already.
	gen, done, err := t.beginUnderlayBackground(visual, rgb, h.painter)
	if done || err != nil {
		return err
	}

	// Paint without the tree's lock.
	sc, occluded, err := h.painter.createPaintedSwapChain(rgb[0], rgb[1], rgb[2])
	if err != nil {
		return err
	}

	// Show the color, unless the visual is gone meanwhile.
	return t.setUnderlayBackground(visual, gen, rgb, sc, occluded)
}

// beginUnderlayBackground returns the gen of visual's underlay for setUnderlayBackground. done
// reports that there is nothing to paint, as the underlay shows rgb already.
func (t *dcompTree) beginUnderlayBackground(visual uintptr, rgb [3]uint8, painter dcompSolidPainter) (gen uint64, done bool, err error) {
	// A closed driver sets no color, not even the one that is shown. isClosed does not wait for a
	// painting in progress, so the tree's lock may be held or not.
	if painter == nil || painter.isClosed() {
		return 0, false, errDCompPainterClosed
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		return 0, false, errNoDComp
	}
	i := t.findUnderlay(visual)
	if i < 0 {
		return 0, false, errUnknownUnderlay
	}
	u := &t.underlays[i]
	if u.hasBg && u.bgRGB == rgb && !u.bgDirty {
		return 0, true, nil
	}
	return u.gen, false, nil
}

// setUnderlayBackground makes sc, painted with rgb, the background of visual's underlay, which must
// still be the one that had gen. It takes the ownership of sc, also if it fails. occluded is what
// sc's present reported.
func (t *dcompTree) setUnderlayBackground(visual uintptr, gen uint64, rgb [3]uint8, sc *_IDXGISwapChain, occluded bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		sc.Release()
		return errNoDComp
	}
	i := t.findUnderlay(visual)
	if i < 0 || t.underlays[i].gen != gen {
		sc.Release()
		return fmt.Errorf("directx: the underlay visual was removed while its background was painted: %w", errUnknownUnderlay)
	}
	u := &t.underlays[i]

	if u.bgVisual != nil {
		// The visual keeps its place. The window shows the replaced swap chain until the next commit.
		if err := u.bgVisual.SetContent(unsafe.Pointer(sc)); err != nil {
			sc.Release()
			return err
		}
		t.retiredBg = append(t.retiredBg, u.bgSwapChain)
	} else {
		bg, err := t.newBackgroundVisual(u, sc)
		if err != nil {
			sc.Release()
			return err
		}
		u.bgVisual = bg
	}
	u.bgSwapChain = sc
	u.hasBg, u.bgRGB, u.bgDirty = true, rgb, occluded
	return nil
}

// newBackgroundVisual returns a visual that shows sc where u was last placed, right below u's visual
// in the tree. It joins the tree last, so that a failure leaves nothing of it there.
func (t *dcompTree) newBackgroundVisual(u *underlayEntry, sc *_IDXGISwapChain) (_ *_IDCompositionVisual, ferr error) {
	bg, err := t.device.CreateVisual()
	if err != nil {
		return nil, err
	}
	defer func() {
		if ferr != nil {
			bg.Release()
		}
	}()
	// One pixel is scaled to the whole rectangle: its color must reach the edges unblended.
	if err := bg.SetBitmapInterpolationMode(_DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR); err != nil {
		return nil, err
	}
	if err := bg.SetBorderMode(_DCOMPOSITION_BORDER_MODE_HARD); err != nil {
		return nil, err
	}
	if err := bg.SetContent(unsafe.Pointer(sc)); err != nil {
		return nil, err
	}
	if err := u.placement().applyToBackground(bg); err != nil {
		return nil, err
	}
	if err := t.root.AddVisual(bg, false, u.visual); err != nil {
		return nil, err
	}
	return bg, nil
}

// removeUnderlayBackground removes the background of visual's underlay, if it has one. It needs no
// painter, so it also works after the driver is closed.
func (t *dcompTree) removeUnderlayBackground(visual uintptr) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.device == nil {
		// The released tree has no backgrounds left.
		return nil
	}
	i := t.findUnderlay(visual)
	if i < 0 {
		return errUnknownUnderlay
	}
	u := &t.underlays[i]
	if !u.hasBg {
		return nil
	}
	// If the visual cannot leave the tree, the underlay keeps it as it is, for another try.
	if err := t.root.RemoveVisual(u.bgVisual); err != nil {
		return err
	}
	t.dropBackgroundLocked(u)
	return nil
}

// dropBackgroundLocked releases u's background visual, which the caller has taken out of the tree,
// and keeps its swap chain until the next commit, as the window still shows it.
func (t *dcompTree) dropBackgroundLocked(u *underlayEntry) {
	_ = u.bgVisual.SetContent(nil)
	u.bgVisual.Release()
	t.retiredBg = append(t.retiredBg, u.bgSwapChain)
	u.bgVisual, u.bgSwapChain = nil, nil
	u.hasBg, u.bgRGB, u.bgDirty = false, [3]uint8{}, false
}

// RemoveUnderlayVisual implements graphicsdriver.DCompSurface. The visual disappears with the host's
// next commit, and so does its background.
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
	u := t.underlays[i]
	t.underlays = slices.Delete(t.underlays, i, i+1)
	if u.bgVisual != nil {
		if t.root != nil {
			if err := t.root.RemoveVisual(u.bgVisual); err != nil {
				// Keep ownership of the still-attached visual and its swap chain and retry
				// detachment before subsequent commits so an orphan background cannot remain.
				t.pendingBgRemoval = append(t.pendingBgRemoval, pendingBgVisual{
					visual:    u.bgVisual,
					swapChain: u.bgSwapChain,
				})
			} else {
				t.dropBackgroundLocked(&u)
			}
		} else {
			t.dropBackgroundLocked(&u)
		}
	}
	if t.root != nil {
		_ = t.root.RemoveVisual(u.visual)
	}
	u.visual.Release()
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
	return t.commitLocked()
}

// underlayVisRect is the part of the window that an underlay shows in, in pixels. It is the zero
// value if the underlay shows nothing.
type underlayVisRect struct {
	visible    bool
	x, y, w, h float32
}

// underlayGeometry is where an underlay shows: hostClip is the clip of the host's visual, in the
// visual's own coordinates, whose origin is that of the underlay's bounds, and vis the same
// rectangle in the window's, for the background. Either both are empty or neither is.
type underlayGeometry struct {
	hostClip _D2D_RECT_F
	vis      underlayVisRect
}

// computeUnderlayGeometry returns where an underlay with bounds shows: in the part of bounds inside
// clip, or in all of bounds when clip is empty, which stands for no clip. A hidden underlay, one
// outside clip and one whose visible part is not representable show nothing: a clip that leaves
// nothing must never count as no clip.
//
// The coordinates are int64 until the visible part is known, whatever the size of int, and only then
// narrowed to what DirectComposition's floats are meant for. Both rectangles of the result come
// from the same narrowed edges, so that the visual and its background cover the same pixels.
func computeUnderlayGeometry(bounds, clip image.Rectangle, visible bool) underlayGeometry {
	if !visible || bounds.Empty() {
		return underlayGeometry{}
	}
	left, top := int64(bounds.Min.X), int64(bounds.Min.Y)
	right, bottom := int64(bounds.Max.X), int64(bounds.Max.Y)
	if !clip.Empty() {
		left, top = max(left, int64(clip.Min.X)), max(top, int64(clip.Min.Y))
		right, bottom = min(right, int64(clip.Max.X)), min(bottom, int64(clip.Max.Y))
	}

	// Edges that have passed each other stay so when narrowed, so one check finds both a clip outside
	// bounds and a visible part that the narrowing leaves nothing of.
	narrow := func(v int64) int64 { return min(max(v, math.MinInt32), math.MaxInt32) }
	left, top, right, bottom = narrow(left), narrow(top), narrow(right), narrow(bottom)
	if left >= right || top >= bottom {
		return underlayGeometry{}
	}

	// The origin is not narrowed, so the differences are taken as float64, which cannot overflow.
	ox, oy := float64(bounds.Min.X), float64(bounds.Min.Y)
	hostClip := _D2D_RECT_F{
		Left:   float32(float64(left) - ox),
		Top:    float32(float64(top) - oy),
		Right:  float32(float64(right) - ox),
		Bottom: float32(float64(bottom) - oy),
	}
	// Far from the origin, a float32 cannot tell neighboring pixels apart.
	if hostClip.Left >= hostClip.Right || hostClip.Top >= hostClip.Bottom {
		return underlayGeometry{}
	}
	return underlayGeometry{
		hostClip: hostClip,
		vis: underlayVisRect{
			visible: true,
			x:       float32(left),
			y:       float32(top),
			w:       float32(right - left),
			h:       float32(bottom - top),
		},
	}
}

// underlayPlacement is what SetUnderlayVisualBounds sets on an underlay's visual and on its
// background's. Without placed, it is how a new visual is: at the window's origin, without a clip.
type underlayPlacement struct {
	placed bool
	x, y   float32
	geom   underlayGeometry
}

func newUnderlayPlacement(hasBounds bool, bounds, clip image.Rectangle, visible bool) underlayPlacement {
	if !hasBounds {
		return underlayPlacement{}
	}
	return underlayPlacement{
		placed: true,
		x:      float32(bounds.Min.X),
		y:      float32(bounds.Min.Y),
		geom:   computeUnderlayGeometry(bounds, clip, visible),
	}
}

// applyToHost places the host's visual.
func (p underlayPlacement) applyToHost(v *_IDCompositionVisual) error {
	if err := v.SetTranslation(p.x, p.y); err != nil {
		return err
	}
	if !p.placed {
		return v.ClearClip()
	}
	return v.SetClipRect(&p.geom.hostClip)
}

// applyToBackground places the background's visual: its one pixel, at the origin, is scaled to the
// visible rectangle and moved there. The clip is transformed with it. A background that shows
// nothing, as before the underlay is placed, is clipped away.
func (p underlayPlacement) applyToBackground(v *_IDCompositionVisual) error {
	m := _D2D_MATRIX_3X2_F{M11: 1, M22: 1}
	var clip _D2D_RECT_F
	if vis := p.geom.vis; p.placed && vis.visible {
		m = _D2D_MATRIX_3X2_F{M11: vis.w, M22: vis.h, M31: vis.x, M32: vis.y}
		clip = _D2D_RECT_F{Right: 1, Bottom: 1}
	}
	if err := v.SetTransform(&m); err != nil {
		return err
	}
	return v.SetClipRect(&clip)
}

var (
	_ graphicsdriver.UnderlaySurface        = (*compositionHost)(nil)
	_ graphicsdriver.DCompSurface           = (*compositionHost)(nil)
	_ graphicsdriver.DCompBackgroundSurface = (*compositionHost)(nil)
)
