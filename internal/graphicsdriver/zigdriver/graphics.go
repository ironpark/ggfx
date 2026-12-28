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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"cmp"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	defaultMaxUploadArenaBytes uint64 = 256 << 20
	// sharedGeometryUniformHeadroom is added when rotating the shared upload arena for
	// large SetVertices/SetQuadInstances calls so the immediately following draw's
	// uniform payloads fit in the same arena and batch without a 0-draw flush.
	sharedGeometryUniformHeadroom uint64 = 64 << 10
)

// Options configures a native Zig graphics driver device. NewGraphics also
// reads the environment variables listed in the package documentation: their
// flags are added to Flags, and they supply Slots and DXFeatureLevel when
// those are left zero.
type Options struct {
	ColorSpace     color.ColorSpace
	Backend        uint32 // BackendAuto, BackendMetal, BackendDX12, BackendVulkan, BackendNull
	Flags          uint32 // Bitmask of DeviceFlag*
	Slots          int    // Command ring slots: 2 (default) or 3
	DXFeatureLevel uint32 // 0 uses default (0xb000 = D3D_FEATURE_LEVEL_11_0)
	LibPath        string // Optional explicit shared library path override
}

var deviceCreated atomic.Bool

// DeviceCreated reports whether this process has successfully created a Zig graphics device.
func DeviceCreated() bool {
	return deviceCreated.Load()
}

// Graphics implements graphicsdriver.Graphics and its optional capabilities
// by batching commands into a linear arena ring submitted to the Zig native library.
type Graphics struct {
	lib        *library
	devMu      sync.RWMutex
	dev        uintptr
	caps       DriverCaps
	colorSpace color.ColorSpace

	ring   ring
	shared sharedUploadArena
	// sharedDefaultCap is the capacity of a default-size shared upload arena, as the native
	// driver last handed one out. A larger arena was sized for one large upload or batch; see
	// shrinkSharedArena.
	sharedDefaultCap int
	closed           atomic.Bool

	occluded atomic.Bool

	mainThreadMu    sync.Mutex
	runOnMainThread func(func())

	// Render-thread handle allocators and pending lifecycle disposals.
	imageIDs               idAllocator
	shaderIDs              idAllocator
	pendingDisposeImages   []uint32
	pendingDisposeShaders  []uint32
	pendingDisposeSurfaces []uint64

	// Active surfaces tracked for damage flushing at Begin().
	surfacesMu sync.Mutex
	surfaces   []*Surface

	// Reusable FFI descriptors kept on heap-resident Graphics.
	batch       Batch
	submitRes   SubmitResult
	uploadArena UploadArena
	readRegions []ReadRegion
	errBuf      [1024]byte

	mainErrMu  sync.Mutex
	mainErrBuf [1024]byte

	// presentOnMainThread bound once, so handing it to the main-thread runner
	// does not allocate a closure per frame. presentErr is its result, and
	// presentSID holds the output surface handle across FFI without escaping a
	// loop-local variable to the heap.
	runPresent func()
	presentErr error
	presentSID uint64

	syncHooksMu    sync.Mutex
	syncHooks      map[uint64][]func()
	syncHooksCount atomic.Int32 // len(syncHooks), updated under syncHooksMu for lock-free empty checks

	// Release callbacks registered for imported external images (DMA-BUF, IOSurface,
	// D3D shared textures), keyed by monotonic non-zero tokens retired once the GPU
	// finishes using each image. extUntrackedIDs tracks external images imported with
	// a nil onRelease (token == 0) so pollRetiredExternalImages still drives native
	// deferred resource reclamation after Dispose.
	extReleaseMu        sync.Mutex
	extReleaseNext      uint64
	extReleases         map[uint64]func()
	extUntrackedIDs     map[uint32]struct{}
	extUntrackedCount   atomic.Int32
	extUntrackedPending bool
	extDispatcher       graphicsdriver.ExternalReleaseDispatcher

	// verticesLost and quadsLost report that a submission failed since the last SetVertices or
	// SetQuadInstances, so the buffer a draw would read may have been discarded with the batch
	// that carried it. The native driver cannot tell: a batch rejected before execution leaves
	// an older binding in place, against which a later draw would validate and draw the wrong
	// geometry. Draws reading them fail until the buffer is set again.
	verticesLost bool
	quadsLost    bool
}

var (
	_ graphicsdriver.Graphics                  = (*Graphics)(nil)
	_ graphicsdriver.MainThreadRunner          = (*Graphics)(nil)
	_ graphicsdriver.DirectCompositionReporter = (*Graphics)(nil)
	_ graphicsdriver.OcclusionReporter         = (*Graphics)(nil)
	_ graphicsdriver.ForcedFrameFinisher       = (*Graphics)(nil)
	_ graphicsdriver.MemoryReporter            = (*Graphics)(nil)
	_ graphicsdriver.InstancedQuadDrawer       = (*Graphics)(nil)
)

func defaultMainThreadMode() uint32 {
	if os.Getenv("GGFX_ZIG_METAL_DISPATCH") == "1" {
		return MainThreadDispatch
	}
	return MainThreadInline
}

// withEnv returns o with the driver's environment variables applied. This is
// the only place they are read, so every caller of NewGraphics sees the same
// settings whether or not it goes through internal/render.
func (o Options) withEnv() Options {
	if os.Getenv("GGFX_DRIVER_DEBUG") == "1" {
		o.Flags |= DeviceFlagDebug
	}
	if os.Getenv("GGFX_METAL_SWAPCHAIN") == "0" {
		o.Flags |= DeviceFlagMetalNoIOSurface
	}
	if o.Slots == 0 {
		if n, err := strconv.Atoi(os.Getenv("GGFX_DRIVER_SLOTS")); err == nil && (n == 2 || n == 3) {
			o.Slots = n
		}
	}
	if runtime.GOOS == "windows" && (o.Backend == BackendAuto || o.Backend == BackendDX12) {
		o.applyDirectXEnv()
	}
	return o
}

// applyDirectXEnv applies GGFX_DIRECTX and GGFX_DIRECTX_FEATURE_LEVEL, with
// the same tokens and fallback variable names as the Go DirectX driver. A
// "featurelevel=" token takes precedence over the standalone variable.
func (o *Options) applyDirectXEnv() {
	level := cmp.Or(os.Getenv("GGFX_DIRECTX_FEATURE_LEVEL"), os.Getenv("EBITENGINE_DIRECTX_FEATURE_LEVEL"))
	env := cmp.Or(os.Getenv("GGFX_DIRECTX"), os.Getenv("EBITENGINE_DIRECTX"), os.Getenv("EBITEN_DIRECTX"))
	if env != "" {
		for tok := range strings.SplitSeq(env, ",") {
			tok = strings.TrimSpace(tok)
			switch {
			case tok == "warp":
				o.Flags |= DeviceFlagWARP
			case tok == "debug":
				o.Flags |= DeviceFlagDebug
			case tok == "dred":
				o.Flags |= DeviceFlagDRED
			case strings.HasPrefix(tok, "featurelevel="):
				if _, ok := parseDXFeatureLevel(tok[len("featurelevel="):]); ok {
					level = tok[len("featurelevel="):]
				}
			}
		}
	}
	if o.DXFeatureLevel == 0 {
		if fl, ok := parseDXFeatureLevel(level); ok {
			o.DXFeatureLevel = fl
		}
	}
}

// parseDXFeatureLevel maps a feature level name to its D3D_FEATURE_LEVEL value.
func parseDXFeatureLevel(s string) (uint32, bool) {
	switch s {
	case "11_0":
		return 0xb000, true
	case "11_1":
		return 0xb100, true
	case "12_0":
		return 0xc000, true
	case "12_1":
		return 0xc100, true
	case "12_2":
		return 0xc200, true
	default:
		return 0, false
	}
}

// NewGraphics loads the native Zig driver library and creates a GPU device.
func NewGraphics(o Options) (*Graphics, error) {
	o = o.withEnv()
	lib, err := loadLibrary(o.LibPath)
	if err != nil {
		return nil, err
	}

	slots := o.Slots
	if slots != 3 {
		slots = 2
	}

	g := &Graphics{
		lib:        lib,
		colorSpace: o.ColorSpace,
	}
	g.runPresent = g.presentOnMainThreadWithHooks

	devOpts := DeviceOptions{
		StructSize:     uint32(unsafe.Sizeof(DeviceOptions{})),
		ABIVersion:     DriverABIVersion,
		Backend:        o.Backend,
		ColorSpace:     uint32(o.ColorSpace),
		Flags:          o.Flags,
		FramesInFlight: uint32(slots),
		DXFeatureLevel: o.DXFeatureLevel,
		MainThreadMode: defaultMainThreadMode(),
	}

	var dev uintptr
	g.errBuf[0] = 0
	st := lib.deviceCreate(&devOpts, &dev, &g.caps, &g.errBuf[0], uintptr(len(g.errBuf)))
	runtime.KeepAlive(&devOpts)
	if st != StatusOK {
		return nil, statusToError("device_create", st, g.errBuf[:])
	}
	if dev == 0 {
		return nil, fmt.Errorf("%w: device_create returned null device", ErrInternal)
	}

	g.dev = dev
	if g.colorSpace == 0 && g.caps.ColorSpace != 0 {
		g.colorSpace = color.ColorSpace(g.caps.ColorSpace)
	}
	g.ring.init(slots)
	g.ring.setShared(&g.shared)
	if g.caps.Flags&CapFlagSharedUploadArena != 0 {
		_ = g.acquireSharedArena(0)
	}
	deviceCreated.Store(true)
	return g, nil
}

func (g *Graphics) maxUploadArenaBytes() uint64 {
	if g.caps.MaxUploadArenaBytes > 0 {
		return g.caps.MaxUploadArenaBytes
	}
	return defaultMaxUploadArenaBytes
}

func (g *Graphics) vertexAlignment() int {
	a := int(g.caps.VertexAlignment)
	if a < 16 {
		a = 16
	}
	if a&(a-1) != 0 {
		a = recent.NextPowerOf2(a)
	}
	return a
}

// acquireSharedArena requests a new or rotated shared upload arena from the
// native driver. Requests exceeding caps.MaxUploadArenaBytes or transient
// allocation failures return false WITHOUT clearing an already-valid g.shared
// mapping (the native driver keeps the previous arena alive on rotation failure),
// allowing callers to fall back to heap payload / HOST_PTR for the current batch
// only while preserving shared-arena zero-copy for subsequent batches.
func (g *Graphics) acquireSharedArena(minBytes uint64) bool {
	if g.dev == 0 || g.caps.Flags&CapFlagSharedUploadArena == 0 {
		return false
	}
	if minBytes > g.maxUploadArenaBytes() {
		return false
	}
	g.errBuf[0] = 0
	g.uploadArena = UploadArena{}
	st := g.lib.acquireUploadArena(g.dev, minBytes, &g.uploadArena, &g.errBuf[0], uintptr(len(g.errBuf)))
	if st == StatusErrDeviceLost {
		g.shared.clear()
		return false
	}
	if st != StatusOK {
		return false
	}
	if !g.shared.set(g.uploadArena) {
		g.shared.clear()
		return false
	}
	if minBytes == 0 {
		if g.sharedDefaultCap == 0 || len(g.shared.buf) < g.sharedDefaultCap {
			g.sharedDefaultCap = len(g.shared.buf)
		}
	}
	return true
}

// shrinkSharedArena rotates an arena larger than the default size back to a default-size one.
// It runs after every successful submit, so an arena acquired for one large upload or batch
// serves only that batch and the slack left after it: the native driver releases the large
// buffer once the GPU is done with it, rather than keeping it as the active arena until the
// slack fills, which in an app that stops drawing never happens.
func (g *Graphics) shrinkSharedArena() {
	if !g.shared.enabled || g.sharedDefaultCap == 0 || len(g.shared.buf) <= g.sharedDefaultCap || g.closed.Load() {
		return
	}
	// On failure the native driver keeps the current arena and g.shared still maps it.
	_ = g.acquireSharedArena(0)
}

// SharedUploadArenaActive reports whether the device is currently writing batch
// payloads directly into a native GPU-mapped shared upload arena.
func (g *Graphics) SharedUploadArenaActive() bool {
	return g.shared.enabled && len(g.shared.buf) > 0
}

// Initialize implements graphicsdriver.Graphics. Device initialization happens in NewGraphics.
func (g *Graphics) Initialize() error {
	if g.closed.Load() {
		return ErrClosed
	}
	return nil
}

// ColorSpace implements graphicsdriver.Graphics.
func (g *Graphics) ColorSpace() color.ColorSpace {
	return g.colorSpace
}

// Caps returns the native driver capabilities reported at device creation.
func (g *Graphics) Caps() DriverCaps {
	return g.caps
}

// DeviceName returns the NUL-terminated adapter/device name reported by the native driver.
func (g *Graphics) DeviceName() string {
	return errBufToString(g.caps.DeviceName[:])
}

// SupportsPixelFormat implements graphicsdriver.Graphics.
func (g *Graphics) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	switch format {
	case graphicsdriver.PixelFormatRGBA8:
		return true
	case graphicsdriver.PixelFormatA8:
		return g.caps.Flags&CapFlagSupportsA8 != 0
	default:
		return false
	}
}

// NeedsClearingScreen implements graphicsdriver.Graphics.
func (g *Graphics) NeedsClearingScreen() bool {
	return g.caps.Flags&CapFlagNeedsClearingScreen != 0
}

// MaxImageSize implements graphicsdriver.Graphics.
func (g *Graphics) MaxImageSize() int {
	return int(g.caps.MaxImageSize)
}

// FlipsY implements graphicsdriver.Graphics.
func (g *Graphics) FlipsY() bool {
	return g.caps.Flags&CapFlagFlipsY != 0
}

// ClipSpaceDepthZeroToOne implements graphicsdriver.Graphics.
func (g *Graphics) ClipSpaceDepthZeroToOne() bool {
	return true
}

// Supports3D reports whether the active native backend advertises first-class
// 3D depth-buffer, cull-mode, and 3D shader support.
func (g *Graphics) Supports3D() bool {
	return g.caps.Flags&CapFlagSupports3D != 0
}

// SupportsInstancedQuads reports whether the active native backend supports
// index-free instanced quad drawing via OP_SET_QUADS / OP_DRAW_QUADS.
func (g *Graphics) SupportsInstancedQuads() bool {
	return g.caps.Flags&CapFlagInstancedQuads != 0
}

// Capabilities implements graphicsdriver.Graphics.
func (g *Graphics) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              g.Supports3D(),
		SupportsInstancedQuads:  g.SupportsInstancedQuads(),
	}
}

// Trim implements graphicsdriver.Graphics. It flushes any pending commands via
// FlushIntermediate so no shared upload slice remains unsubmitted, clears the
// Go-side shared upload arena view (native trim releases the mapped arena),
// shrinks idle Go-side slot scratch buffers, and invokes ggfx_device_trim.
// The shared upload arena is lazily re-acquired at the next frame boundary.
func (g *Graphics) Trim() error {
	if g.closed.Load() {
		return ErrClosed
	}
	if g.ring.cur().cmdCount > 0 {
		if err := g.submitCurrent(FlushIntermediate); err != nil {
			return err
		}
	}
	g.shared.clear()
	for i := range g.ring.n {
		s := &g.ring.slots[i]
		if s.cmdCount == 0 && s.payLen == 0 {
			s.payRaw = nil
			s.payload = nil
			if s.cmdCapBytes() > minCmdBytes {
				s.cmds = make([]uint64, minCmdBytes/8)
			}
		}
	}
	g.errBuf[0] = 0
	st := g.lib.deviceTrim(g.dev, &g.errBuf[0], uintptr(len(g.errBuf)))
	err := statusToError("device_trim", st, g.errBuf[:])
	if st == StatusOK {
		// A failure is a lost device, which the next submission reports.
		if pollErr := g.pollRetiredExternalImages(); pollErr == nil && len(g.pendingDisposeImages) == 0 {
			g.clearUntrackedExternalPending()
		}
	}
	return err
}

// SupportsDirectComposition implements graphicsdriver.DirectCompositionReporter.
func (g *Graphics) SupportsDirectComposition() bool {
	return g.caps.Flags&CapFlagDirectComposition != 0
}

// IsOccluded implements graphicsdriver.OcclusionReporter.
func (g *Graphics) IsOccluded() bool {
	return g.occluded.Load()
}

// SetMainThreadRunner implements graphicsdriver.MainThreadRunner.
func (g *Graphics) SetMainThreadRunner(f func(func())) {
	g.mainThreadMu.Lock()
	g.runOnMainThread = f
	g.mainThreadMu.Unlock()
	if f == nil {
		g.clearSyncPresentHooks()
	}

	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 {
		return
	}
	mode := defaultMainThreadMode()
	if f != nil {
		mode = MainThreadDeferred
	}
	g.lib.setMainThreadMode(g.dev, mode)
}

// FinishForcedFrame implements graphicsdriver.ForcedFrameFinisher.
func (g *Graphics) FinishForcedFrame() error {
	if g.closed.Load() {
		return ErrClosed
	}
	g.errBuf[0] = 0
	st := g.lib.finishForcedFrame(g.dev, &g.errBuf[0], uintptr(len(g.errBuf)))
	return statusToError("finish_forced_frame", st, g.errBuf[:])
}

// DebugStats queries live resource and batch execution statistics from the native driver.
func (g *Graphics) DebugStats() (DebugStats, error) {
	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 {
		return DebugStats{}, ErrClosed
	}
	var out DebugStats
	st := g.lib.debugStats(g.dev, &out)
	if st != StatusOK {
		return DebugStats{}, statusToError("debug_stats", st, nil)
	}
	return out, nil
}

// MemoryStats implements graphicsdriver.MemoryReporter. It reports false for a closed device,
// a driver library built before ggfx_memory_stats, and a backend that does not count.
func (g *Graphics) MemoryStats() (graphicsdriver.MemoryStats, bool) {
	g.devMu.RLock()
	defer g.devMu.RUnlock()
	if g.closed.Load() || g.dev == 0 || g.lib.fnMemoryStats == 0 {
		return graphicsdriver.MemoryStats{}, false
	}
	out := MemoryStats{StructSize: uint32(unsafe.Sizeof(MemoryStats{}))}
	if g.lib.memoryStats(g.dev, &out) != StatusOK {
		return graphicsdriver.MemoryStats{}, false
	}
	st := graphicsdriver.MemoryStats{
		ImageBytes:          int64(out.ImageBytes),
		Images:              int(out.ImageCount),
		ReleasedImageBytes:  int64(out.ReleasedImageBytes),
		PooledBufferBytes:   int64(out.PooledBufferBytes),
		PooledBuffers:       int(out.PooledBufferCount),
		InFlightBufferBytes: int64(out.InFlightBufferBytes),
		InFlightBuffers:     int(out.InFlightBufferCount),
		InFlightSubmissions: int(out.InFlightSubmissions),
		UploadArenaBytes:    int64(out.UploadArenaBytes),
		ReadbackBufferBytes: int64(out.ReadbackBufferBytes),
		CommandBuffers:      int64(out.CommittedCmdBuffers),
	}
	if out.Flags&memoryStatsDeviceAllocated != 0 {
		st.DeviceAllocatedBytes = int64(out.DeviceAllocatedBytes)
	}
	return st, true
}

// Begin implements graphicsdriver.Graphics.
func (g *Graphics) Begin() error {
	if g.closed.Load() {
		return ErrClosed
	}
	cur := g.ring.cur()
	// Lazily re-acquire the shared upload arena if Trim() cleared it or an earlier
	// acquisition failed transiently, including for headless FlushIntermediate workloads.
	if cur.cmdCount == 0 && !g.shared.enabled && g.caps.Flags&CapFlagSharedUploadArena != 0 {
		_ = g.acquireSharedArena(0)
	}
	// Emit OP_SET_DAMAGE for dirty surfaces at the head of the batch.
	g.surfacesMu.Lock()
	for _, s := range g.surfaces {
		if !s.damageDirty {
			continue
		}
		s.damageDirty = false
		// encodeSetDamage reads nil as "whole surface" and an empty slice as "nothing".
		rects := s.damageRects
		if s.damageFull {
			rects = nil
		} else if rects == nil {
			rects = []image.Rectangle{}
		}
		cur.encodeSetDamage(s.id, rects)
		cur.damageSurfaces = append(cur.damageSurfaces, s)
	}
	g.surfacesMu.Unlock()
	return nil
}

// End implements graphicsdriver.Graphics.
func (g *Graphics) End(mode graphicsdriver.FlushMode) error {
	if g.closed.Load() {
		return ErrClosed
	}
	cur := g.ring.cur()
	if mode == graphicsdriver.FlushModeIntermediate && cur.cmdCount == 0 {
		return nil
	}
	return g.submitCurrent(uint32(mode))
}

// batchUse is how much of a slot one batch consumed.
type batchUse struct {
	cmd, pay int  // bytes of commands and of heap payload
	shared   bool // payload/vertices went to the shared upload arena
}

// stageBatch stamps cur with the next sequence number and describes it in
// g.batch, ready to hand to the native driver.
func (g *Graphics) stageBatch(cur *slot) batchUse {
	g.ring.nextSeq++
	cur.seq = g.ring.nextSeq
	cur.fillBatch(&g.batch)

	use := batchUse{cmd: cur.cmdLen, shared: cur.usingShared}
	if !use.shared {
		use.pay = cur.payLen
	}
	return use
}

func (g *Graphics) queueDisposeImage(id uint32) {
	g.pendingDisposeImages = append(g.pendingDisposeImages, id)
	g.ring.cur().encodeDisposeImage(id)
	g.imageIDs.deferRelease(id)
	if g.extUntrackedCount.Load() != 0 {
		g.markUntrackedExternalDisposed(id)
	}
}

func (g *Graphics) queueDisposeShader(id uint32) {
	g.pendingDisposeShaders = append(g.pendingDisposeShaders, id)
	g.ring.cur().encodeDisposeShader(id)
	g.shaderIDs.deferRelease(id)
}

func (g *Graphics) queueDisposeSurface(handle uint64) {
	g.pendingDisposeSurfaces = append(g.pendingDisposeSurfaces, handle)
	g.ring.cur().encodeDisposeSurface(handle)
}

// requeuePendingDisposals encodes any disposals from a rejected batch at the front
// of the next empty slot so native resources are never stranded after recoverable errors.
func (g *Graphics) requeuePendingDisposals() {
	cur := g.ring.cur()
	for _, id := range g.pendingDisposeImages {
		cur.encodeDisposeImage(id)
	}
	for _, id := range g.pendingDisposeShaders {
		cur.encodeDisposeShader(id)
	}
	for _, handle := range g.pendingDisposeSurfaces {
		cur.encodeDisposeSurface(handle)
	}
}

// retireBatch empties cur once the native driver has consumed or rejected the
// staged batch (st is its status), invalidates uncommitted created images when
// the batch failed (matching the ABI v3 replayer's HandleUndo rollback),
// settles disposed IDs, and folds the batch's size into the frame's peak usage.
func (g *Graphics) retireBatch(cur *slot, use batchUse, st int32) {
	if use.shared {
		g.shared.advanceBatch()
	}
	if st != StatusOK {
		for _, img := range cur.createdImages {
			img.createFailed = true
			id := img.id
			img.id = 0
			// If img was NOT also disposed in this same batch, its ID was never
			// placed in imageIDs.pending and the native replayer rolled it back,
			// so recycle it immediately (unless the device itself is lost).
			// If img WAS disposed in this same batch, its ID is already tracked
			// in imageIDs.pending / pendingDisposeImages and will be released once
			// the re-queued idempotent dispose commits.
			if st != StatusErrDeviceLost && !img.disposed && id != 0 {
				g.imageIDs.release(id)
			}
		}
		if st != StatusErrDeviceLost && len(cur.damageSurfaces) > 0 {
			g.surfacesMu.Lock()
			for _, s := range cur.damageSurfaces {
				if !s.disposed.Load() {
					s.damageDirty = true
				}
			}
			g.surfacesMu.Unlock()
		}
	}
	cur.reset()
	if st == StatusOK {
		g.imageIDs.commit()
		g.shaderIDs.commit()
		g.pendingDisposeImages = g.pendingDisposeImages[:0]
		g.pendingDisposeShaders = g.pendingDisposeShaders[:0]
		g.pendingDisposeSurfaces = g.pendingDisposeSurfaces[:0]
	}
	cur.frameMaxCmd = max(cur.frameMaxCmd, use.cmd)
	cur.frameMaxPay = max(cur.frameMaxPay, use.pay)
}

func (g *Graphics) submitCurrent(flushMode uint32) error {
	cur := g.ring.cur()
	use := g.stageBatch(cur)
	var hooks []surfaceHooks
	if g.caps.Backend == BackendDX12 {
		if flushMode == FlushPresent {
			hooks = g.takeSyncHooksForPresent()
		} else {
			g.requestSyncHooks()
		}
	}

	g.errBuf[0] = 0
	st := g.lib.submit(g.dev, &g.batch, flushMode, &g.submitRes, &g.errBuf[0], uintptr(len(g.errBuf)))
	runtime.KeepAlive(cur)
	runtime.KeepAlive(&g.batch)
	runtime.KeepAlive(&g.submitRes)

	g.retireBatch(cur, use, st)
	if flushMode != FlushIntermediate {
		// End of frame: size the slot for the frame's peak, then move on.
		frameCmd, framePay := cur.frameMaxCmd, cur.frameMaxPay
		cur.frameMaxCmd, cur.frameMaxPay = 0, 0
		cur.shrink(frameCmd, framePay)
		g.ring.advance()
	}

	if st != StatusOK {
		if g.caps.Backend == BackendDX12 && st != StatusErrDeviceLost {
			// The hooks wait for the next present.
			g.putBackSyncHooks(hooks)
		} else {
			g.clearSyncPresentHooks()
		}
		g.verticesLost, g.quadsLost = true, true
		if st != StatusErrDeviceLost && !g.closed.Load() {
			g.requeuePendingDisposals()
		}
		return submitError(st, g.errBuf[:])
	}

	// The frame was submitted, so this is no rollback.
	var compositionErr error
	if g.submitRes.Flags&ResultFlagCompositionFailed != 0 {
		compositionErr = statusToError("composition", StatusErrInternal, g.errBuf[:])
	}

	g.shrinkSharedArena()
	// A failure is a lost device, which the next submission reports.
	_ = g.pollRetiredExternalImages()

	// Re-acquire the shared upload arena at frame boundaries if initial
	// acquisition failed transiently or Trim() reclaimed the previous mapping.
	if flushMode != FlushIntermediate && !g.shared.enabled && g.caps.Flags&CapFlagSharedUploadArena != 0 && !g.closed.Load() {
		_ = g.acquireSharedArena(0)
	}

	g.occluded.Store(g.submitRes.Flags&ResultFlagOccluded != 0)

	if g.caps.Backend == BackendDX12 {
		if err := g.finishSyncPresent(hooks); err != nil {
			return errors.Join(err, compositionErr)
		}
		return compositionErr
	}

	if g.submitRes.Flags&ResultFlagNeedsMainThreadPresent != 0 {
		g.mainThreadMu.Lock()
		runner := g.runOnMainThread
		g.mainThreadMu.Unlock()

		g.presentErr = nil
		if runner != nil {
			runner(g.runPresent)
		} else {
			g.presentOnMainThread(false)
		}
		if g.presentErr != nil {
			g.clearSyncPresentHooks()
			return g.presentErr
		}
		if flushMode == FlushPresent {
			g.flushRemainingSyncHooks(runner)
		}
		return nil
	}

	if flushMode == FlushPresent {
		g.mainThreadMu.Lock()
		runner := g.runOnMainThread
		g.mainThreadMu.Unlock()
		g.flushRemainingSyncHooks(runner)
	}

	return nil
}

func (g *Graphics) hasMainThreadRunner() bool {
	g.mainThreadMu.Lock()
	ok := g.runOnMainThread != nil
	g.mainThreadMu.Unlock()
	return ok
}

// tryAppendSyncPresentHook registers fn for the next DirectX 12 present of the surface, unless the
// surface is disposed or the driver says that its frame cannot wait for fn any more. All checks and
// registration happen under syncHooksMu so Dispose cannot leave orphaned hooks and no submission can
// come between them.
func (g *Graphics) tryAppendSyncPresentHook(s *Surface, fn func()) bool {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	if s.disposed.Load() {
		return false
	}
	if !g.lib.surfaceTrySyncPresent(g.dev, s.id) {
		return false
	}
	g.appendSyncPresentHookLocked(s.id, fn)
	return true
}

// appendSyncPresentHookIfLive registers fn for s's next present only if s is still live under
// syncHooksMu, making registration linearizable with Surface.Dispose clearing g.syncHooks[s.id].
func (g *Graphics) appendSyncPresentHookIfLive(s *Surface, fn func()) bool {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	if s.disposed.Load() {
		return false
	}
	g.appendSyncPresentHookLocked(s.id, fn)
	return true
}

// requestSyncHooks requests the presents of the registered hooks again, before a submission that might
// start their frame. The present before might have consumed the request of a hook registered while it was
// submitted.
func (g *Graphics) requestSyncHooks() {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	for id := range g.syncHooks {
		g.lib.surfaceRequestMainThreadPresent(g.dev, id)
	}
}

func (g *Graphics) appendSyncPresentHook(surfaceID uint64, fn func()) {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	g.appendSyncPresentHookLocked(surfaceID, fn)
}

func (g *Graphics) appendSyncPresentHookLocked(surfaceID uint64, fn func()) {
	if g.syncHooks == nil {
		g.syncHooks = make(map[uint64][]func())
	}
	g.syncHooks[surfaceID] = append(g.syncHooks[surfaceID], fn)
	g.syncHooksCount.Store(int32(len(g.syncHooks)))
}

func (g *Graphics) deleteSyncPresentHook(surfaceID uint64) {
	g.syncHooksMu.Lock()
	delete(g.syncHooks, surfaceID)
	g.syncHooksCount.Store(int32(len(g.syncHooks)))
	g.syncHooksMu.Unlock()
}

func (g *Graphics) clearSyncPresentHooks() {
	g.syncHooksMu.Lock()
	clear(g.syncHooks)
	g.syncHooksCount.Store(0)
	g.syncHooksMu.Unlock()
}

func (g *Graphics) takeSurfaceSyncHooks(surfaceID uint64) []func() {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	hooks := g.syncHooks[surfaceID]
	delete(g.syncHooks, surfaceID)
	g.syncHooksCount.Store(int32(len(g.syncHooks)))
	return hooks
}

func (g *Graphics) takeAllSyncHooksOrdered() []func() {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	if len(g.syncHooks) == 0 {
		return nil
	}
	ids := make([]uint64, 0, len(g.syncHooks))
	for id := range g.syncHooks {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var out []func()
	for _, id := range ids {
		out = append(out, g.syncHooks[id]...)
		delete(g.syncHooks, id)
	}
	g.syncHooksCount.Store(0)
	return out
}

// surfaceHooks are the SyncNextPresent hooks of one surface, in the order they were registered.
type surfaceHooks struct {
	surfaceID uint64
	fns       []func()
}

// takeSyncHooksForPresent removes and returns the hooks to run with the present about to be
// submitted, and requests that the driver leave the commits of their surfaces to
// finishSyncPresent. SyncNextPresent already did, for the frame's draws, but the present before
// might have consumed the request of a hook registered while it was submitted.
func (g *Graphics) takeSyncHooksForPresent() []surfaceHooks {
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	if len(g.syncHooks) == 0 {
		return nil
	}
	hooks := make([]surfaceHooks, 0, len(g.syncHooks))
	for id, fns := range g.syncHooks {
		hooks = append(hooks, surfaceHooks{id, fns})
		g.lib.surfaceRequestMainThreadPresent(g.dev, id)
	}
	clear(g.syncHooks)
	g.syncHooksCount.Store(0)
	slices.SortFunc(hooks, func(a, b surfaceHooks) int { return cmp.Compare(a.surfaceID, b.surfaceID) })
	return hooks
}

// putBackSyncHooks makes hooks run with the next present, before those registered since.
func (g *Graphics) putBackSyncHooks(hooks []surfaceHooks) {
	if len(hooks) == 0 {
		return
	}
	g.syncHooksMu.Lock()
	defer g.syncHooksMu.Unlock()
	if g.syncHooks == nil {
		g.syncHooks = make(map[uint64][]func(), len(hooks))
	}
	for _, h := range hooks {
		g.syncHooks[h.surfaceID] = append(h.fns, g.syncHooks[h.surfaceID]...)
	}
	g.syncHooksCount.Store(int32(len(g.syncHooks)))
}

// finishSyncPresent ends a DirectX 12 submission: it runs hooks on the main thread, and then has the
// driver show the frames that waited for them, in one commit with what they changed.
//
// No lock is held while the hooks run, as they call SetUnderlayVisualBounds and CommitDComp, and as
// the main thread might be waiting for one. If the main thread no longer runs anything, the frames
// are shown all the same.
func (g *Graphics) finishSyncPresent(hooks []surfaceHooks) error {
	if len(hooks) > 0 {
		g.mainThreadMu.Lock()
		runner := g.runOnMainThread
		g.mainThreadMu.Unlock()
		if runner != nil {
			runner(func() {
				for _, h := range hooks {
					for _, fn := range h.fns {
						fn()
					}
				}
			})
		}
	}
	if g.submitRes.Flags&ResultFlagNeedsMainThreadPresent == 0 {
		return nil
	}
	g.errBuf[0] = 0
	st := g.lib.finishSyncPresent(g.dev, &g.errBuf[0], uintptr(len(g.errBuf)))
	// The submission's result is from before the frames that waited for the hooks were presented.
	g.occluded.Store(g.lib.isOccluded(g.dev) != 0)
	return statusToError("finish_sync_present", st, g.errBuf[:])
}

func (g *Graphics) flushRemainingSyncHooks(runner func(func())) {
	if g.syncHooksCount.Load() == 0 {
		return
	}
	if runner == nil {
		g.clearSyncPresentHooks()
		return
	}
	hooks := g.takeAllSyncHooksOrdered()
	if len(hooks) == 0 {
		return
	}
	runner(func() {
		withCATransaction(func() {
			for _, fn := range hooks {
				fn()
			}
		})
	})
}

func (g *Graphics) presentOnMainThreadWithHooks() {
	g.presentOnMainThread(true)
}

func runHooksAndEndCATransaction(hooks []func()) {
	panicking := true
	defer func() {
		caTransactionEnd(!panicking)
	}()
	for _, fn := range hooks {
		fn()
	}
	panicking = false
}

func (g *Graphics) presentNextInCATransaction() (uint64, error) {
	txActive := caTransactionBegin()

	g.mainErrMu.Lock()
	g.mainErrBuf[0] = 0
	g.presentSID = 0
	st := g.lib.presentNextOnMainThread(g.dev, false, &g.presentSID, &g.mainErrBuf[0], uintptr(len(g.mainErrBuf)))
	sid := g.presentSID
	var err error
	if st != StatusOK {
		err = statusToError("present_on_main_thread", st, g.mainErrBuf[:])
	}
	g.mainErrMu.Unlock()

	if err != nil {
		if txActive {
			caTransactionEnd(false)
		}
		return 0, err
	}
	if sid == 0 {
		// Nothing was presented: commit without flushing an empty CATransaction.
		if txActive {
			caTransactionEnd(false)
		}
		return 0, nil
	}
	hooks := g.takeSurfaceSyncHooks(sid)
	if len(hooks) > 0 {
		if txActive {
			runHooksAndEndCATransaction(hooks)
			return sid, nil
		}
		for _, fn := range hooks {
			fn()
		}
		return sid, nil
	}
	if txActive {
		caTransactionEnd(true)
	}
	return sid, nil
}

func (g *Graphics) presentOnMainThread(runHooks bool) {
	if !runHooks {
		g.clearSyncPresentHooks()
	}
	if runHooks && g.lib.fnPresentNextOnMainThread != 0 {
		for g.syncHooksCount.Load() > 0 || g.lib.fnPresentOnMainThread == 0 {
			sid, err := g.presentNextInCATransaction()
			if err != nil {
				g.presentErr = err
				return
			}
			if sid == 0 {
				g.presentErr = nil
				return
			}
		}
	}
	g.mainErrMu.Lock()
	g.mainErrBuf[0] = 0
	st := g.lib.presentOnMainThread(g.dev, &g.mainErrBuf[0], uintptr(len(g.mainErrBuf)))
	err := statusToError("present_on_main_thread", st, g.mainErrBuf[:])
	g.mainErrMu.Unlock()
	g.presentErr = err
}

// SetVertices implements graphicsdriver.Graphics.
// When the shared upload arena is active and can accept both vertices and
// indices (respecting caps.VertexAlignment and caps.MaxUploadArenaBytes), the
// geometry is copied directly into the GPU-mapped shared arena with zero
// runtime.Pinner calls. On overflow inside a batch that already wrote to the
// shared arena, on oversized uploads, or when the arena is unavailable, it
// falls back to HOST_PTR + Pinner so the native driver performs a single copy.
func (g *Graphics) SetVertices(vertices []float32, indices []uint32) error {
	if g.closed.Load() {
		return ErrClosed
	}
	if len(vertices) == 0 || len(indices) == 0 {
		return nil
	}
	if err := validateSetVerticesLen(len(vertices), len(indices)); err != nil {
		return err
	}

	if err := g.encodeSetVertices(vertices, indices); err != nil {
		return err
	}
	g.verticesLost = false
	return nil
}

func (g *Graphics) geometryArenaRequest(need uint64, cur *slot) uint64 {
	capLimit := min(g.maxUploadArenaBytes(), uint64(cur.payloadLimit()))
	if need >= capLimit {
		return need
	}
	if capLimit-need < sharedGeometryUniformHeadroom {
		return capLimit
	}
	return need + sharedGeometryUniformHeadroom
}

func (g *Graphics) encodeSetVertices(vertices []float32, indices []uint32) error {
	cur := g.ring.cur()
	vAlign := g.vertexAlignment()
	if cur.encodeSetVerticesShared(vertices, indices, vAlign) {
		return nil
	}

	// Only rotate the shared arena at an empty-payload batch boundary so we
	// never invalidate earlier shared records in the current batch.
	if !cur.usingShared && cur.payLen == 0 && !cur.forceHeap && g.shared.enabled {
		vBytes := uint64(len(vertices)) * 4
		iBytes := uint64(len(indices)) * 4
		if vBytes <= math.MaxUint32 && iBytes <= math.MaxUint32 {
			if need, ok := sharedVerticesNeed(vBytes, iBytes, vAlign); ok && need <= g.maxUploadArenaBytes() && need <= uint64(cur.payloadLimit()) {
				req := g.geometryArenaRequest(need, cur)
				if g.acquireSharedArena(req) && cur.encodeSetVerticesShared(vertices, indices, vAlign) {
					return nil
				}
			}
		}
	}

	return cur.encodeSetVerticesHost(vertices, indices)
}

// SetQuadInstances implements graphicsdriver.InstancedQuadDrawer.
func (g *Graphics) SetQuadInstances(quads []graphics.QuadInstance) error {
	if g.closed.Load() {
		return ErrClosed
	}
	if !g.SupportsInstancedQuads() {
		return fmt.Errorf("%w: instanced quads unsupported by backend", ErrUnsupported)
	}
	if len(quads) == 0 {
		return nil
	}
	if err := validateSetQuadsLen(len(quads)); err != nil {
		return err
	}

	if err := g.encodeSetQuads(quads); err != nil {
		return err
	}
	g.quadsLost = false
	return nil
}

func (g *Graphics) encodeSetQuads(quads []graphics.QuadInstance) error {
	cur := g.ring.cur()
	vAlign := g.vertexAlignment()
	if cur.encodeSetQuadsShared(quads, vAlign) {
		return nil
	}

	if !cur.usingShared && cur.payLen == 0 && !cur.forceHeap && g.shared.enabled {
		qBytes := uint64(len(quads)) * uint64(graphics.QuadInstanceBytes)
		if qBytes <= math.MaxUint32 {
			if need, ok := sharedQuadsNeed(qBytes, vAlign); ok && need <= g.maxUploadArenaBytes() && need <= uint64(cur.payloadLimit()) {
				req := g.geometryArenaRequest(need, cur)
				if g.acquireSharedArena(req) && cur.encodeSetQuadsShared(quads, vAlign) {
					return nil
				}
			}
		}
	}

	return cur.encodeSetQuadsHost(quads)
}

// DrawQuads implements graphicsdriver.InstancedQuadDrawer.
func (g *Graphics) DrawQuads(
	dst graphicsdriver.Image,
	srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image,
	shader graphicsdriver.Shader,
	dstRegions []graphicsdriver.QuadDstRegion,
	quadOffset int,
	blend graphicsdriver.Blend,
	uniforms []uint32,
	versions graphicsdriver.UniformVersions,
) error {
	if g.closed.Load() {
		return ErrClosed
	}
	if !g.SupportsInstancedQuads() {
		return fmt.Errorf("%w: instanced quads unsupported by backend", ErrUnsupported)
	}
	dstImg, ok := dst.(*Image)
	if !ok || dstImg == nil || dstImg.g != g {
		return fmt.Errorf("%w: invalid destination image", ErrInvalidArgument)
	}
	if dstImg.disposed || dstImg.createFailed {
		return fmt.Errorf("%w: destination image is not live", ErrUnknownHandle)
	}
	if dstImg.external {
		return fmt.Errorf("%w: cannot draw into an external image", ErrInvalidArgument)
	}
	sh, ok := shader.(*Shader)
	if !ok || sh == nil || sh.g != g {
		return fmt.Errorf("%w: invalid shader", ErrInvalidArgument)
	}
	if sh.disposed {
		return fmt.Errorf("%w: shader is disposed", ErrUnknownHandle)
	}
	wantUniforms := int(InternalUniformDwords) + int(sh.userUniformDwords)
	if len(uniforms) != wantUniforms {
		return fmt.Errorf("%w: uniforms length %d != expected %d", ErrInvalidArgument, len(uniforms), wantUniforms)
	}
	if versions.Internal == 0 {
		return fmt.Errorf("%w: internal uniform version must not be 0", ErrInvalidArgument)
	}
	if sh.userUniformDwords > 0 && versions.User == 0 {
		return fmt.Errorf("%w: user uniform version must not be 0", ErrInvalidArgument)
	}
	if quadOffset < 0 || uint64(quadOffset) > math.MaxUint32 {
		return fmt.Errorf("%w: quad offset %d out of range [0,%d]", ErrInvalidArgument, quadOffset, uint32(math.MaxUint32))
	}
	if len(dstRegions) == 0 {
		return nil
	}
	for i, r := range dstRegions {
		if r.QuadCount < 0 || uint64(r.QuadCount) > math.MaxUint32 {
			return fmt.Errorf("%w: region %d quad count %d out of range [0,%d]", ErrInvalidArgument, i, r.QuadCount, uint32(math.MaxUint32))
		}
	}

	var srcIDs [MaxSrcImages]uint32
	for i, src := range srcs {
		if src == nil {
			continue
		}
		srcImg, ok := src.(*Image)
		if !ok || srcImg.g != g {
			return fmt.Errorf("%w: invalid source image at slot %d", ErrInvalidArgument, i)
		}
		if srcImg.disposed || srcImg.createFailed {
			return fmt.Errorf("%w: source image at slot %d is not live", ErrUnknownHandle, i)
		}
		srcIDs[i] = srcImg.id
	}

	if g.quadsLost {
		return fmt.Errorf("%w: DrawQuads: the quad instances were lost with a failed submission; call SetQuadInstances again", ErrInvalidArgument)
	}

	abiBlend := Blend{
		SrcRGB: uint8(blend.BlendFactorSourceRGB),
		SrcA:   uint8(blend.BlendFactorSourceAlpha),
		DstRGB: uint8(blend.BlendFactorDestinationRGB),
		DstA:   uint8(blend.BlendFactorDestinationAlpha),
		OpRGB:  uint8(blend.BlendOperationRGB),
		OpA:    uint8(blend.BlendOperationAlpha),
	}

	encode := func(s *slot) bool {
		return s.encodeDrawQuads(
			dstImg.id, sh.id, srcIDs, uint32(quadOffset), abiBlend,
			dstRegions, uniforms, versions, sh.userUniformDwords,
		)
	}
	if encode(g.ring.cur()) {
		return nil
	}

	if g.ring.cur().cmdCount > 0 {
		if err := g.submitCurrent(FlushIntermediate); err != nil {
			return err
		}
	}

	cur := g.ring.cur()
	if g.shared.enabled && !g.shared.canFitDrawUniforms(sh.userUniformDwords) {
		need := g.shared.drawUniformsNeed(sh.userUniformDwords)
		if !g.acquireSharedArena(need) {
			cur.forceHeap = true
		}
	}
	if !encode(cur) {
		if !cur.forceHeap && g.shared.enabled {
			cur.forceHeap = true
			if encode(cur) {
				return nil
			}
		}
		if cur.cmdCount == 0 && cur.payLen == 0 {
			cur.forceHeap = false
		}
		return fmt.Errorf("%w: uniform payload exceeds slot limit", ErrOutOfMemory)
	}
	return nil
}

// DrawTriangles implements graphicsdriver.Graphics.
func (g *Graphics) DrawTriangles(
	dst graphicsdriver.Image,
	srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image,
	shader graphicsdriver.Shader,
	dstRegions []graphicsdriver.DstRegion,
	indexOffset int,
	blend graphicsdriver.Blend,
	renderState graphicsdriver.RenderState,
	uniforms []uint32,
	versions graphicsdriver.UniformVersions,
) error {
	if g.closed.Load() {
		return ErrClosed
	}
	var abiRenderState RenderState
	if renderState != (graphicsdriver.RenderState{}) {
		if !g.Supports3D() {
			return fmt.Errorf("%w: 3D depth/cull render state requires 3D support", ErrUnsupported)
		}
		if renderState.DepthTest > graphicsdriver.DepthAlways || renderState.CullMode > graphicsdriver.CullFront {
			return fmt.Errorf("%w: invalid render state %+v", ErrInvalidArgument, renderState)
		}
		var depthWrite uint8
		if renderState.DepthWrite {
			depthWrite = 1
		}
		abiRenderState = RenderState{
			DepthFunc:  uint8(renderState.DepthTest),
			DepthWrite: depthWrite,
			CullMode:   uint8(renderState.CullMode),
		}
	}

	dstImg, ok := dst.(*Image)
	if !ok || dstImg == nil || dstImg.g != g {
		return fmt.Errorf("%w: invalid destination image", ErrInvalidArgument)
	}
	if dstImg.disposed || dstImg.createFailed {
		return fmt.Errorf("%w: destination image is not live", ErrUnknownHandle)
	}
	if dstImg.external {
		return fmt.Errorf("%w: cannot draw into an external image", ErrInvalidArgument)
	}
	sh, ok := shader.(*Shader)
	if !ok || sh == nil || sh.g != g {
		return fmt.Errorf("%w: invalid shader", ErrInvalidArgument)
	}
	if sh.disposed {
		return fmt.Errorf("%w: shader is disposed", ErrUnknownHandle)
	}

	wantUniforms := int(InternalUniformDwords) + int(sh.userUniformDwords)
	if len(uniforms) != wantUniforms {
		return fmt.Errorf("%w: uniforms length %d != expected %d", ErrInvalidArgument, len(uniforms), wantUniforms)
	}
	if versions.Internal == 0 {
		return fmt.Errorf("%w: internal uniform version must not be 0", ErrInvalidArgument)
	}
	if sh.userUniformDwords > 0 && versions.User == 0 {
		return fmt.Errorf("%w: user uniform version must not be 0", ErrInvalidArgument)
	}
	if indexOffset < 0 || uint64(indexOffset) > math.MaxUint32 {
		return fmt.Errorf("%w: index offset %d out of range [0,%d]", ErrInvalidArgument, indexOffset, uint32(math.MaxUint32))
	}
	if len(dstRegions) == 0 {
		return nil
	}
	for i, r := range dstRegions {
		if r.IndexCount < 0 || uint64(r.IndexCount) > math.MaxUint32 {
			return fmt.Errorf("%w: region %d index count %d out of range [0,%d]", ErrInvalidArgument, i, r.IndexCount, uint32(math.MaxUint32))
		}
	}

	var srcIDs [MaxSrcImages]uint32
	for i, src := range srcs {
		if src == nil {
			continue
		}
		srcImg, ok := src.(*Image)
		if !ok || srcImg.g != g {
			return fmt.Errorf("%w: invalid source image at slot %d", ErrInvalidArgument, i)
		}
		if srcImg.disposed || srcImg.createFailed {
			return fmt.Errorf("%w: source image at slot %d is not live", ErrUnknownHandle, i)
		}
		srcIDs[i] = srcImg.id
	}

	if g.verticesLost {
		return fmt.Errorf("%w: DrawTriangles: the vertices were lost with a failed submission; call SetVertices again", ErrInvalidArgument)
	}

	abiBlend := Blend{
		SrcRGB: uint8(blend.BlendFactorSourceRGB),
		SrcA:   uint8(blend.BlendFactorSourceAlpha),
		DstRGB: uint8(blend.BlendFactorDestinationRGB),
		DstA:   uint8(blend.BlendFactorDestinationAlpha),
		OpRGB:  uint8(blend.BlendOperationRGB),
		OpA:    uint8(blend.BlendOperationAlpha),
	}

	encode := func(s *slot) bool {
		return s.encodeDrawTriangles(
			dstImg.id, sh.id, srcIDs, uint32(indexOffset), abiBlend, abiRenderState,
			dstRegions, uniforms, versions, sh.userUniformDwords,
		)
	}
	if encode(g.ring.cur()) {
		return nil
	}

	// Payload arena near limit: flush pending commands and retry in a fresh slot.
	if g.ring.cur().cmdCount > 0 {
		if err := g.submitCurrent(FlushIntermediate); err != nil {
			return err
		}
	}

	cur := g.ring.cur()
	if g.shared.enabled && !g.shared.canFitDrawUniforms(sh.userUniformDwords) {
		need := g.shared.drawUniformsNeed(sh.userUniformDwords)
		if !g.acquireSharedArena(need) {
			cur.forceHeap = true
		}
	}
	if !encode(cur) {
		if !cur.forceHeap && g.shared.enabled {
			cur.forceHeap = true
			if encode(cur) {
				return nil
			}
		}
		if cur.cmdCount == 0 && cur.payLen == 0 {
			cur.forceHeap = false
		}
		return fmt.Errorf("%w: uniform payload exceeds slot limit", ErrOutOfMemory)
	}
	return nil
}

// Close implements graphicsdriver.Graphics. It flushes any pending disposal commands,
// destroys the native device, and reports any detected native memory leaks.
func (g *Graphics) Close() error {
	if !g.closed.CompareAndSwap(false, true) {
		return nil
	}

	var flushErr error
	if g.ring.cur().cmdCount > 0 {
		flushErr = g.submitCurrent(FlushIntermediate)
	}
	for i := range g.ring.n {
		g.ring.slots[i].pinner.Unpin()
	}

	g.devMu.Lock()
	g.shared.clear()
	if g.dev == 0 {
		g.devMu.Unlock()
		g.drainExternalReleases()
		return flushErr
	}

	g.errBuf[0] = 0
	st := g.lib.deviceDestroy(g.dev, &g.errBuf[0], uintptr(len(g.errBuf)))
	g.dev = 0
	destroyErr := statusToError("device_destroy", st, g.errBuf[:])
	g.devMu.Unlock()

	g.drainExternalReleases()
	return errors.Join(flushErr, destroyErr)
}

// idAllocator hands out handle IDs starting at 1 and reuses released ones,
// most recently released first.
//
// An ID released with deferRelease stays unavailable until commit, which runs
// once the batch carrying its OP_DISPOSE_* has reached the native driver. A
// synchronous call such as NewShader therefore never reuses an ID whose
// disposal is still queued.
type idAllocator struct {
	next    uint32
	free    []uint32
	pending []uint32
}

func (a *idAllocator) alloc() uint32 {
	if n := len(a.free); n > 0 {
		id := a.free[n-1]
		a.free = a.free[:n-1]
		return id
	}
	a.next++
	return a.next
}

// release makes id available again at once. Use it only for an ID the native
// driver never persisted (e.g. failed synchronous create or rolled-back batch).
func (a *idAllocator) release(id uint32) {
	if id != 0 {
		a.free = append(a.free, id)
	}
}

func (a *idAllocator) deferRelease(id uint32) {
	if id != 0 {
		a.pending = append(a.pending, id)
	}
}

// commit makes every deferred ID available.
func (a *idAllocator) commit() {
	a.free = append(a.free, a.pending...)
	a.pending = a.pending[:0]
}
