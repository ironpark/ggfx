// Copyright 2022 The Ebiten Authors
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
	"cmp"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

const frameCount = 2

// blendFactorToD3D returns f as a D3D11_BLEND or a D3D12_BLEND, which have the same values. alpha
// tells a factor of the alpha channel, which cannot be a *_COLOR value.
// See https://learn.microsoft.com/en-us/windows/win32/api/d3d12/ns-d3d12-d3d12_render_target_blend_desc.
func blendFactorToD3D[B _D3D11_BLEND | _D3D12_BLEND](f graphicsdriver.BlendFactor, alpha bool) B {
	switch f {
	case graphicsdriver.BlendFactorZero:
		return B(_D3D12_BLEND_ZERO)
	case graphicsdriver.BlendFactorOne:
		return B(_D3D12_BLEND_ONE)
	case graphicsdriver.BlendFactorSourceColor:
		if alpha {
			return B(_D3D12_BLEND_SRC_ALPHA)
		}
		return B(_D3D12_BLEND_SRC_COLOR)
	case graphicsdriver.BlendFactorOneMinusSourceColor:
		if alpha {
			return B(_D3D12_BLEND_INV_SRC_ALPHA)
		}
		return B(_D3D12_BLEND_INV_SRC_COLOR)
	case graphicsdriver.BlendFactorSourceAlpha:
		return B(_D3D12_BLEND_SRC_ALPHA)
	case graphicsdriver.BlendFactorOneMinusSourceAlpha:
		return B(_D3D12_BLEND_INV_SRC_ALPHA)
	case graphicsdriver.BlendFactorDestinationColor:
		if alpha {
			return B(_D3D12_BLEND_DEST_ALPHA)
		}
		return B(_D3D12_BLEND_DEST_COLOR)
	case graphicsdriver.BlendFactorOneMinusDestinationColor:
		if alpha {
			return B(_D3D12_BLEND_INV_DEST_ALPHA)
		}
		return B(_D3D12_BLEND_INV_DEST_COLOR)
	case graphicsdriver.BlendFactorDestinationAlpha:
		return B(_D3D12_BLEND_DEST_ALPHA)
	case graphicsdriver.BlendFactorOneMinusDestinationAlpha:
		return B(_D3D12_BLEND_INV_DEST_ALPHA)
	case graphicsdriver.BlendFactorSourceAlphaSaturated:
		return B(_D3D12_BLEND_SRC_ALPHA_SAT)
	default:
		panic(fmt.Sprintf("directx: invalid blend factor: %d", f))
	}
}

// blendOperationToD3D returns o as a D3D11_BLEND_OP or a D3D12_BLEND_OP, which have the same
// values.
func blendOperationToD3D[O _D3D11_BLEND_OP | _D3D12_BLEND_OP](o graphicsdriver.BlendOperation) O {
	switch o {
	case graphicsdriver.BlendOperationAdd:
		return O(_D3D12_BLEND_OP_ADD)
	case graphicsdriver.BlendOperationSubtract:
		return O(_D3D12_BLEND_OP_SUBTRACT)
	case graphicsdriver.BlendOperationReverseSubtract:
		return O(_D3D12_BLEND_OP_REV_SUBTRACT)
	case graphicsdriver.BlendOperationMin:
		return O(_D3D12_BLEND_OP_MIN)
	case graphicsdriver.BlendOperationMax:
		return O(_D3D12_BLEND_OP_MAX)
	default:
		panic(fmt.Sprintf("directx: invalid blend operation: %d", o))
	}
}

// The Direct3D 11 and 12 blend enums are the same, which blendFactorToD3D and blendOperationToD3D
// rely on.
var (
	_ [0]struct{} = [_D3D11_BLEND_ZERO - _D3D11_BLEND(_D3D12_BLEND_ZERO)]struct{}{}
	_ [0]struct{} = [_D3D11_BLEND_SRC_ALPHA_SAT - _D3D11_BLEND(_D3D12_BLEND_SRC_ALPHA_SAT)]struct{}{}
	_ [0]struct{} = [_D3D11_BLEND_OP_ADD - _D3D11_BLEND_OP(_D3D12_BLEND_OP_ADD)]struct{}{}
	_ [0]struct{} = [_D3D11_BLEND_OP_MAX - _D3D11_BLEND_OP(_D3D12_BLEND_OP_MAX)]struct{}{}
)

func parseFeatureLevel(str string) (_D3D_FEATURE_LEVEL, bool) {
	switch str {
	case "11_0":
		return _D3D_FEATURE_LEVEL_11_0, true
	case "11_1":
		return _D3D_FEATURE_LEVEL_11_1, true
	case "12_0":
		return _D3D_FEATURE_LEVEL_12_0, true
	case "12_1":
		return _D3D_FEATURE_LEVEL_12_1, true
	case "12_2":
		return _D3D_FEATURE_LEVEL_12_2, true
	default:
		return 0, false
	}
}

func hwndFromDescriptor(desc graphicsdriver.SurfaceDescriptor) (windows.HWND, error) {
	if desc.Transparent {
		return 0, errors.New("directx: a transparent surface is not supported")
	}
	if desc.Kind != graphicsdriver.SurfaceKindHWND {
		return 0, fmt.Errorf("directx: NewSurface needs SurfaceKindHWND but got %s", desc.Kind)
	}
	if err := desc.Validate(); err != nil {
		return 0, err
	}
	return windows.HWND(desc.HWND), nil
}

var deviceCreated atomic.Bool

// DeviceCreated reports whether this process has asked for a DirectX driver, and so made its
// Direct3D device, which a process that draws through the remote driver never does; its tests
// check that it stays so.
func DeviceCreated() bool {
	return deviceCreated.Load()
}

// NewGraphics creates an implementation of graphicsdriver.Graphics for DirectX.
// The returned graphics value is nil iff the error is not nil.
func NewGraphics() (graphicsdriver.Graphics, error) {
	deviceCreated.Store(true)
	if !isD3DCompilerDLLAvailable() {
		return nil, fmt.Errorf("directx: d3dcompiler_*.dll is missing in this environment")
	}

	var useWARP bool
	var useDebugLayer bool
	var useDRED bool
	version := 11

	// Specify the feature level 11 by default.
	// Some old cards don't work well with the default feature level (#2447, #2486).
	featureLevel := _D3D_FEATURE_LEVEL_11_0

	// Parse a special environment variable for backward compatibility.
	if env := cmp.Or(os.Getenv("GGFX_DIRECTX_FEATURE_LEVEL"), os.Getenv("EBITENGINE_DIRECTX_FEATURE_LEVEL")); env != "" {
		if fl, ok := parseFeatureLevel(env); ok {
			featureLevel = fl
		}
	}

	// Ebitengine's names are read too, for backward compatibility.
	env := cmp.Or(os.Getenv("GGFX_DIRECTX"), os.Getenv("EBITENGINE_DIRECTX"), os.Getenv("EBITEN_DIRECTX"))

	for t := range strings.SplitSeq(env, ",") {
		t := strings.TrimSpace(t)
		switch {
		case t == "warp":
			useWARP = true
		case t == "debug":
			useDebugLayer = true
		case t == "dred":
			useDRED = true
		case strings.HasPrefix(t, "version="):
			v, err := strconv.Atoi(t[len("version="):])
			if err != nil {
				continue
			}
			version = v
		case strings.HasPrefix(t, "featurelevel="):
			fl, ok := parseFeatureLevel(t[len("featurelevel="):])
			if !ok {
				continue
			}
			featureLevel = fl
		}
	}

	switch version {
	case 11:
		g, err := newGraphics11(useWARP, useDebugLayer)
		if err != nil {
			return nil, err
		}
		return g, nil
	case 12:
		g, err := newGraphics12(useWARP, useDebugLayer, useDRED, featureLevel)
		if err != nil {
			return nil, err
		}
		return g, nil
	default:
		panic(fmt.Sprintf("directx: unexpected DirectX version: %d", version))
	}
}

type graphicsInfra struct {
	*graphicsInfraResources

	allowTearing bool

	// occluded reports whether the screen is invisible or not: whether no swap chain presented at the
	// last present was visible.
	// occluded is updated on the rendering thread and read on the goroutine running the game loop.
	occluded atomic.Bool

	// hooks are the hooks registered with the surfaces' SyncNextPresent.
	hooks syncHooks

	cleanup runtime.Cleanup
}

type graphicsInfraResources struct {
	factory *_IDXGIFactory
}

// newGraphicsInfra takes the ownership of the given factory.
func newGraphicsInfra(factory *_IDXGIFactory) (*graphicsInfra, error) {
	g := &graphicsInfra{
		graphicsInfraResources: &graphicsInfraResources{
			factory: factory,
		},
	}
	g.cleanup = runtime.AddCleanup(g, (*graphicsInfraResources).releaseResources, g.graphicsInfraResources)

	if f, err := g.factory.QueryInterface(&_IID_IDXGIFactory5); err == nil && f != nil {
		factory := (*_IDXGIFactory5)(f)
		defer factory.Release()

		var allowTearing int32
		if err := factory.CheckFeatureSupport(_DXGI_FEATURE_PRESENT_ALLOW_TEARING, unsafe.Pointer(&allowTearing), uint32(unsafe.Sizeof(allowTearing))); err == nil && allowTearing != 0 {
			g.allowTearing = true
		}
	}

	return g, nil
}

func (g *graphicsInfra) release() {
	if g == nil {
		return
	}
	g.cleanup.Stop()
	g.releaseResources()
}

func (g *graphicsInfraResources) releaseResources() {
	if g.factory != nil {
		g.factory.Release()
		g.factory = nil
	}
}

// appendAdapters appends found adapters to the given adapters.
// Releasing them is the caller's responsibility.
//
// warpForDX12 is valid only for DirectX 12.
func (g *graphicsInfra) appendAdapters(adapters []*_IDXGIAdapter1, warpForDX12 bool) (_ []*_IDXGIAdapter1, ferr error) {
	origLen := len(adapters)
	defer func() {
		if ferr != nil {
			for _, a := range adapters[origLen:] {
				a.Release()
			}
		}
	}()

	f, err := g.factory.QueryInterface(&_IID_IDXGIFactory4)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("directx: IID_IDXGIFactory4 was not available")
	}
	factory4 := (*_IDXGIFactory4)(f)
	defer factory4.Release()

	if warpForDX12 {
		a, err := factory4.EnumWarpAdapter()
		if err != nil {
			return nil, err
		}
		adapters = append(adapters, a)
		return adapters, nil
	}

	for i := uint32(0); ; i++ {
		a, err := factory4.EnumAdapters1(i)
		if errors.Is(err, _DXGI_ERROR_NOT_FOUND) {
			break
		}
		if err != nil {
			return nil, err
		}

		adapters = append(adapters, a)
	}

	return adapters, nil
}

// swapChain is the swap chain of one surface. The factory and the device are shared by all the swap
// chains.
type swapChain struct {
	infra *graphicsInfra

	// device is the Direct3D 11 device or the Direct3D 12 command queue the swap chain was created
	// with, to create it anew in another alpha mode.
	device unsafe.Pointer

	swapChain  *_IDXGISwapChain
	swapChain4 *_IDXGISwapChain4

	// tree is non-nil when the swap chain is presented through the surface's DirectComposition
	// visual tree instead of being bound directly to the window (#3477). The surface owns the tree.
	tree *dcompTree

	// attachPending reports whether the composition swap chain is not in tree's visual yet. A new
	// swap chain has no contents, so attaching it at once would show the window without its screen
	// until the first present reached the compositor. It is attached after that instead (see
	// commitComposition).
	attachPending bool

	// attachReady reports, while attachPending, that the swap chain's first frame was presented. It stays
	// set if showing it failed, for the next present to try again.
	attachReady bool

	// presentAfterHooks reports, during a present with a hook, that the visual might show the swap chain
	// already, so that it is presented after the hook, right before the commit.
	presentAfterHooks bool

	// previous is the swap chain that tree's visual still shows while attachPending, which swapChain
	// replaces. It is nil if the visual shows nothing yet.
	previous *_IDXGISwapChain

	// reusePrevious reports whether previous has the size and the alpha mode of swapChain, so that it
	// becomes spare once it is replaced.
	reusePrevious bool

	// spare is a swap chain like swapChain that no visual shows, for the next frame with a hook of
	// SyncNextPresent (see detach). It is nil until the second such frame, and after Trim or a
	// reallocation. The GPU does not use its buffers.
	spare *_IDXGISwapChain

	// commitPending reports whether the back buffers were resized since the last commit of tree. The
	// commit waits for the present, so that it does not show what the host changed in the tree
	// earlier than the frame.
	commitPending bool

	// transparent reports whether a composition swap chain was created with premultiplied alpha
	// rather than with its alpha ignored. It follows tree.transparent at the next reallocation.
	transparent bool

	bufferCount int

	// bufferWidth and bufferHeight are the allocated size of the swap chain's back buffers, which
	// can exceed the window size (see canReuseBuffers).
	bufferWidth  int
	bufferHeight int

	// shrinkRequested is set by Trim when a DirectComposition swap chain's back buffers are
	// oversized relative to the current window size, so that they shrink back to the actual window
	// size instead of staying at the high-water mark. The shrink is applied before the next draw to
	// the surface's screen, or when its screen image is recreated, never to a surface the frame
	// does not draw and present (see the drivers' beginSurfaceDraw).
	shrinkRequested bool

	// occluded reports whether the window was invisible at the last present.
	occluded bool
}

// newSwapChain creates a swap chain presented in the given window. device is the Direct3D 11 device
// or the Direct3D 12 command queue. tree is the window's DirectComposition visual tree, or nil to
// bind the swap chain directly to the window.
func (g *graphicsInfra) newSwapChain(width, height int, device unsafe.Pointer, window windows.HWND, tree *dcompTree) (_ *swapChain, ferr error) {
	s := &swapChain{
		infra:  g,
		device: device,
	}
	defer func() {
		if ferr != nil {
			s.release()
		}
	}()

	// If the window was created without a redirection surface (see internal/glfw), it can only
	// display content through a DirectComposition visual tree. Presenting this way also avoids the
	// momentary distortion that a plain HWND swap chain shows while the window is being resized
	// (#3477).
	if tree != nil {
		if err := s.initComposition(width, height, tree); err != nil {
			return nil, err
		}
	}

	if s.swapChain == nil {
		// Create a plain HWND swap chain.
		//
		// DXGI_ALPHA_MODE_PREMULTIPLIED doesn't work with a HWND well. The DirectX debug layer reports:
		//
		//     IDXGIFactory::CreateSwapChain: Alpha blended swapchains must be created with CreateSwapChainForComposition,
		//     or CreateSwapChainForCoreWindow with the DXGI_SWAP_CHAIN_FLAG_FOREGROUND_LAYER flag
		//
		// Use *_SEQUENTIAL swap effects to follow the Mozilla way:
		// https://searchfox.org/firefox-main/rev/24cab6a0399d3dd76568e424d9a720b2be4f56df/gfx/layers/d3d11/CompositorD3D11.cpp#160-201
		desc := &_DXGI_SWAP_CHAIN_DESC{
			BufferDesc: _DXGI_MODE_DESC{
				Width:  uint32(width),
				Height: uint32(height),
				Format: _DXGI_FORMAT_B8G8R8A8_UNORM,
			},
			SampleDesc: _DXGI_SAMPLE_DESC{
				Count:   1,
				Quality: 0,
			},
			BufferUsage:  _DXGI_USAGE_RENDER_TARGET_OUTPUT,
			BufferCount:  frameCount,
			OutputWindow: window,
			Windowed:     1,
			SwapEffect:   _DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
		}

		s.bufferCount = int(desc.BufferCount)

		if g.allowTearing {
			desc.Flags |= uint32(_DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING)
		}
		sc, err := g.factory.CreateSwapChain(device, desc)
		if err != nil {
			return nil, err
		}
		s.swapChain = sc
	}

	s.querySwapChain4()

	// MakeWindowAssociation should be called after swap chain creation. It only applies to a swap
	// chain bound directly to a window, not to a composition swap chain.
	// https://docs.microsoft.com/en-us/windows/win32/api/dxgi/nf-dxgi-idxgifactory-makewindowassociation
	if s.tree == nil {
		if err := g.factory.MakeWindowAssociation(window, _DXGI_MWA_NO_WINDOW_CHANGES|_DXGI_MWA_NO_ALT_ENTER); err != nil {
			return nil, err
		}
	}

	s.bufferWidth = width
	s.bufferHeight = height

	return s, nil
}

func (s *swapChain) querySwapChain4() {
	if s.swapChain4 != nil {
		s.swapChain4.Release()
		s.swapChain4 = nil
	}
	if s4, err := s.swapChain.QueryInterface(&_IID_IDXGISwapChain4); err == nil && s4 != nil {
		s.swapChain4 = (*_IDXGISwapChain4)(s4)
	}
}

// release releases the swap chain. The DirectComposition tree belongs to the surface, which releases
// it. The caller must make sure that the GPU no longer uses the swap chain's buffers, and that no
// reference to them remains.
func (s *swapChain) release() {
	if s.swapChain4 != nil {
		s.swapChain4.Release()
		s.swapChain4 = nil
	}
	if s.swapChain != nil {
		s.swapChain.Release()
		s.swapChain = nil
	}
	s.releasePrevious()
	s.releaseSpare()
	s.attachPending = false
	s.commitPending = false
	if s.tree != nil {
		s.infra.hooks.forget(s)
		s.tree.swapChain = nil
	}
	s.tree = nil
}

func (s *swapChain) releasePrevious() {
	if s.previous != nil {
		s.previous.Release()
		s.previous = nil
	}
}

// releaseSpare releases the swap chain kept for the next frame with a hook.
func (s *swapChain) releaseSpare() {
	if s.spare != nil {
		s.spare.Release()
		s.spare = nil
	}
}

// windowHasNoRedirectionBitmap reports whether the window was created without a redirection surface
// (WS_EX_NOREDIRECTIONBITMAP). Such a window shows nothing unless its content is presented through
// DirectComposition (#3477).
func windowHasNoRedirectionBitmap(window windows.HWND) bool {
	return _GetWindowLongW(window, _GWL_EXSTYLE)&_WS_EX_NOREDIRECTIONBITMAP != 0
}

// newSurfaceDCompTree returns the DirectComposition visual tree for a new surface in window, or nil
// if the window has a redirection surface and its swap chain is bound directly to it.
func newSurfaceDCompTree(window windows.HWND) (*dcompTree, error) {
	if !windowHasNoRedirectionBitmap(window) {
		return nil, nil
	}
	return newDCompTree(window)
}

// createCompositionSwapChain creates a swap chain that can be presented through a
// DirectComposition visual tree. transparent creates it with premultiplied alpha, so what is below
// it shows where it is transparent; otherwise its alpha is ignored.
func (g *graphicsInfra) createCompositionSwapChain(width, height int, device unsafe.Pointer, transparent bool) (*_IDXGISwapChain, error) {
	f, err := g.factory.QueryInterface(&_IID_IDXGIFactory4)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("directx: IDXGIFactory4 is not available")
	}
	factory4 := (*_IDXGIFactory4)(f)
	defer factory4.Release()

	alphaMode := _DXGI_ALPHA_MODE_IGNORE
	if transparent {
		alphaMode = _DXGI_ALPHA_MODE_PREMULTIPLIED
	}
	desc := &_DXGI_SWAP_CHAIN_DESC1{
		Width:       uint32(width),
		Height:      uint32(height),
		Format:      _DXGI_FORMAT_B8G8R8A8_UNORM,
		SampleDesc:  _DXGI_SAMPLE_DESC{Count: 1},
		BufferUsage: _DXGI_USAGE_RENDER_TARGET_OUTPUT,
		BufferCount: frameCount,
		Scaling:     _DXGI_SCALING_STRETCH,
		SwapEffect:  _DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
		AlphaMode:   alphaMode,
	}
	if g.allowTearing {
		desc.Flags |= uint32(_DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING)
	}

	return factory4.CreateSwapChainForComposition(device, desc, nil)
}

// supportsComposition reports whether a swap chain can be presented through a DirectComposition
// visual tree.
func (g *graphicsInfra) supportsComposition(device unsafe.Pointer) bool {
	// Some Direct3D implementations export the required entry points without implementing them
	// (#3489), so create the objects and release them right away.
	swapChain, err := g.createCompositionSwapChain(1, 1, device, false)
	if err != nil {
		return false
	}
	swapChain.Release()

	dcompDevice, err := _DCompositionCreateDevice(nil)
	if err != nil {
		return false
	}
	dcompDevice.Release()

	return true
}

// initComposition creates a composition swap chain in the alpha mode tree asks for. On success, it
// stores the swap chain and the tree in s. tree shows the swap chain from its first present.
func (s *swapChain) initComposition(width, height int, tree *dcompTree) error {
	transparent := tree.transparent.Load()
	swapChain, err := s.infra.createCompositionSwapChain(width, height, s.device, transparent)
	if err != nil {
		return err
	}

	s.tree = tree
	s.bufferCount = frameCount
	s.setCompositionSwapChain(swapChain, transparent)

	return nil
}

// setCompositionSwapChain makes swapChain the composition swap chain to draw to. tree's visual keeps
// showing the one it replaces, if any, until commitComposition.
func (s *swapChain) setCompositionSwapChain(swapChain *_IDXGISwapChain, transparent bool) {
	if s.swapChain != nil {
		if s.attachPending {
			// The current swap chain was never shown. The visual still shows s.previous, if any.
			s.swapChain.Release()
		} else {
			s.previous = s.swapChain
		}
	}
	s.swapChain = swapChain
	s.querySwapChain4()
	s.transparent = transparent
	s.reusePrevious = false
	s.attachPending = true
	s.attachReady = false
	s.commitPending = false
	s.infra.hooks.forget(s)
	s.tree.swapChain = s
	// Whether the replaced swap chain was visible says nothing about the new one, whose first
	// present must not be a mere test, as it is what makes the new one ready to attach.
	s.occluded = false
}

// detachRequested reports whether the next frame must be drawn to a swap chain that tree's visual does
// not show, as a hook of SyncNextPresent waits for the frame, but the current swap chain is shown.
//
// While the compositor is stalled, the frames go to the shown swap chain. The compositor might not have
// let go of the spare one, and it would keep any new one until it goes on.
func (s *swapChain) detachRequested() bool {
	return s.tree != nil && !s.attachPending && s.infra.hooks.queuedFor(s.tree) && !s.tree.compositorStalled()
}

// detach makes a swap chain like the current one, but which tree's visual does not show, the one to
// draw to. The visual keeps showing the current one until the frame's present. The caller must
// release all the references to the current back buffers and get the new ones; the GPU might still
// use the current ones.
func (s *swapChain) detach() error {
	sc := s.spare
	s.spare = nil
	if sc == nil {
		var err error
		sc, err = s.infra.createCompositionSwapChain(s.bufferWidth, s.bufferHeight, s.device, s.transparent)
		if err != nil {
			return err
		}
	}
	s.setCompositionSwapChain(sc, s.transparent)
	s.reusePrevious = true
	return nil
}

// beginFrame starts a frame on the swap chain's screen, before its first draw chooses the swap chain to
// draw to. frameBegun ends the choice. See syncHooks.
func (s *swapChain) beginFrame() { s.infra.hooks.beginFrame(s.tree) }

func (s *swapChain) frameBegun() { s.infra.hooks.frameBegun(s.tree, !s.attachPending) }

// alphaModeChangeRequested reports whether the host asked, with SetOpaque, for the other alpha mode
// than the composition swap chain has, so that it must be created anew.
func (s *swapChain) alphaModeChangeRequested() bool {
	return s.tree != nil && s.tree.transparent.Load() != s.transparent
}

// reallocRequested reports whether the swap chain must be reallocated before the next draw to its
// screen, to shrink oversized buffers or to change the alpha mode.
func (s *swapChain) reallocRequested() bool {
	return s.shrinkRequested || s.alphaModeChangeRequested()
}

// alignSwapChainBufferSize rounds size up so a continuous resize does not reallocate the buffers on
// every step.
func alignSwapChainBufferSize(size int) int {
	const unit = 1024
	return (size + unit - 1) / unit * unit
}

// requestShrinkIfOversized schedules a DirectComposition swap chain to shrink back to the actual
// window size before the next draw to its screen. Trim must never call ResizeBuffers outside a
// frame.
func (s *swapChain) requestShrinkIfOversized(width, height int) {
	if s == nil || s.tree == nil || width <= 0 || height <= 0 {
		return
	}
	if s.bufferWidth > width || s.bufferHeight > height {
		s.shrinkRequested = true
	}
}

// canReuseBuffers reports whether a width x height window can be presented with the current back
// buffers, without reallocating them. Only composition swap chains qualify, since the window clips
// their possibly oversized buffers; a plain HWND swap chain must always match the window (#3477).
func (s *swapChain) canReuseBuffers(width, height int) bool {
	return s.tree != nil && !s.reallocRequested() && width <= s.bufferWidth && height <= s.bufferHeight
}

// resize reallocates the back buffers. A composition swap chain whose alpha mode the host changed
// is created anew in that mode instead, and so is one that must be detached (see detachRequested); the
// visual keeps showing the current one until the new one's first present. The caller must release all the
// references to the current back buffers and make sure that the GPU no longer uses them.
func (s *swapChain) resize(width, height int) error {
	if s.swapChain == nil {
		return fmt.Errorf("directx: swap chain must be initialized at resize, but is not")
	}

	// Grow a composition swap chain's buffers with headroom unless Trim requested shrinking back
	// to the actual window size. A plain HWND swap chain always matches its buffers to the window.
	bufferWidth, bufferHeight := width, height
	if s.tree != nil && !s.shrinkRequested {
		bufferWidth = alignSwapChainBufferSize(max(width, s.bufferWidth))
		bufferHeight = alignSwapChainBufferSize(max(height, s.bufferHeight))
	}

	// Neither the spare swap chain nor the shown one fits the new buffers.
	s.releaseSpare()
	s.reusePrevious = false
	// The buffers have no frame until the next present, so no other surface's present may commit them.
	s.infra.hooks.forget(s)

	if s.alphaModeChangeRequested() || s.detachRequested() {
		// The alpha mode of a swap chain is fixed at its creation.
		transparent := s.tree.transparent.Load()
		sc, err := s.infra.createCompositionSwapChain(bufferWidth, bufferHeight, s.device, transparent)
		if err != nil {
			return err
		}
		s.setCompositionSwapChain(sc, transparent)
		s.bufferWidth = bufferWidth
		s.bufferHeight = bufferHeight
		return nil
	}

	var flag uint32
	if s.infra.allowTearing {
		flag |= uint32(_DXGI_SWAP_CHAIN_FLAG_ALLOW_TEARING)
	}
	if err := s.swapChain.ResizeBuffers(uint32(s.bufferCount), uint32(bufferWidth), uint32(bufferHeight), _DXGI_FORMAT_B8G8R8A8_UNORM, flag); err != nil {
		return err
	}
	s.bufferWidth = bufferWidth
	s.bufferHeight = bufferHeight

	// Let the DirectComposition visual pick up the resized swap chain, once it is presented.
	// Callers clear shrinkRequested only after resize and back-buffer / RTV recreation have all
	// succeeded.
	s.commitPending = s.tree != nil
	return nil
}

// commitComposition commits the DirectComposition tree after a present, if the swap chain needs it:
// to show a new swap chain whose first frame was presented, or a resized one. For a new swap chain,
// the caller must wait for the GPU to finish the frame first; otherwise the compositor might show
// the visual before the frame is ready. After a failure, the next present tries again, and the error is
// returned only if it is not for the first time (see dcompTree.commitResult).
func (s *swapChain) commitComposition() error {
	s.infra.hooks.forget(s)
	if s.attachPending {
		if !s.attachReady {
			return nil
		}
		s.attachReady = false
		if err := s.tree.setSwapChain(s.swapChain, s.previous); err != nil {
			s.attachReady = true
			return s.commitFailed(err)
		}
		_ = s.tree.commitResult(nil)
		s.attachPending = false
		s.commitPending = false
		if s.reusePrevious {
			s.spare, s.previous = s.previous, nil
			s.reusePrevious = false
		}
		s.releasePrevious()
		return nil
	}
	if s.commitPending {
		if err := s.tree.commit(); err != nil {
			return s.commitFailed(err)
		}
		_ = s.tree.commitResult(nil)
		s.commitPending = false
	}
	return nil
}

// commitFailed makes the next present try again the commit that failed with err, and returns the error to
// report.
func (s *swapChain) commitFailed(err error) error {
	s.infra.hooks.forget(s)
	s.infra.hooks.retry = append(s.infra.hooks.retry, s)
	return s.tree.commitResult(err)
}

func (s *swapChain) currentBackBufferIndex() (int, error) {
	if s.swapChain4 == nil {
		return 0, fmt.Errorf("directx: IDXGISwapChain4 is not available")
	}
	return int(s.swapChain4.GetCurrentBackBufferIndex()), nil
}

// present presents the swap chain. waitForVsync reports whether the present waits for the vertical
// blank. present reports whether the swap chain was visible.
func (s *swapChain) present(waitForVsync bool) (bool, error) {
	if s.swapChain == nil {
		return false, fmt.Errorf("directx: swap chain must be initialized at present, but is not")
	}

	var syncInterval uint32
	var flags _DXGI_PRESENT
	if s.occluded {
		// The screen is not visible. Test whether we can resume.
		flags |= _DXGI_PRESENT_TEST
	} else {
		// Do actual rendering only when the screen is visible.
		if waitForVsync {
			syncInterval = 1
		}
	}

	occluded, err := s.swapChain.Present(syncInterval, uint32(flags))
	if err != nil {
		return false, err
	}
	s.occluded = occluded

	return !occluded, nil
}

func (s *swapChain) getBuffer(buffer uint32, riid *windows.GUID) (unsafe.Pointer, error) {
	return s.swapChain.GetBuffer(buffer, riid)
}

// present presents the given swap chains, those of the surfaces drawn since the previous present, and
// updates occluded. If onPresented is non-nil, it is called immediately after each swap chain
// succeeds so per-surface state (such as drawn and backBufferIndex) stays synchronized even if a
// later swap chain fails. Errors across swap chains are combined with errors.Join.
//
// The DirectComposition trees that show a new or a resized swap chain are committed after all the
// presents. waitForGPU waits for the GPU to be idle; it is only called if one of the swap chains is new or
// has a hook.
//
// Only the first visible swap chain is presented with the sync interval 1, and the rest with 0. Each
// present with the sync interval 1 blocks until a vertical blank, so presenting every window that way
// would wait for one vertical blank per window and divide the frame rate by the number of windows.
// A flip model swap chain presented with the sync interval 0 still does not tear without
// DXGI_PRESENT_ALLOW_TEARING: the compositor shows its latest frame at the next vertical blank.
//
// A swap chain with a hook of SyncNextPresent is presented with the sync interval 0, and waits for the
// compositor to process the last commit instead, which comes once per vertical blank too. By then, the
// compositor has also let go of the swap chain that the commit replaced, which this frame might
// present again. The frame is normally in a detached swap chain, so nothing shows until the commit after
// the hook.
//
// The compositor might show the swap chain already, though: if the hook came only after the frame's first
// draw, or if the compositor makes no frames, such as while the display is off, and the wait gave up (see
// dcompTree.waitForCommit). The present and the commit are then done back to back, after the hook. They
// can still fall on different vertical blanks, if rarely.
func (g *graphicsInfra) present(swapChains []*swapChain, onPresented func(i int) error, waitForGPU func() error) error {
	occluded := true
	var waited bool
	var needsGPU bool
	var errs []error

	present := func(i int, waitForVsync bool) {
		s := swapChains[i]
		wasOccluded := s.occluded
		visible, err := s.present(waitForVsync)
		if err != nil {
			errs = append(errs, err)
			// The next present shows what is drawn already.
			g.hooks.frameBegun(s.tree, !s.attachPending)
			return
		}
		if onPresented != nil {
			if err := onPresented(i); err != nil {
				errs = append(errs, err)
			}
		}
		if visible {
			occluded = false
		}
		// An occluded swap chain is only tested and does not wait, so the next one takes the wait.
		if !wasOccluded {
			if waitForVsync {
				waited = true
			}
			s.attachReady = s.attachPending
		}
	}

	for i, s := range swapChains {
		s.attachReady = false
		hooked := g.hooks.presentingFor(s.tree)
		s.presentAfterHooks = false
		if hooked {
			processed := s.tree.waitForCommit()
			s.presentAfterHooks = !s.attachPending || !processed
		}
		if !s.presentAfterHooks {
			present(i, !hooked && !waited)
		}
		if hooked || s.attachReady {
			needsGPU = true
		}
	}

	if needsGPU {
		if err := waitForGPU(); err != nil {
			errs = append(errs, err)
			// The frames might be unfinished, so show none of the new swap chains.
			for _, s := range swapChains {
				s.attachReady = false
			}
		}
	}

	for i, s := range swapChains {
		if g.hooks.presentingFor(s.tree) {
			g.hooks.run(s.tree)
			if s.presentAfterHooks {
				present(i, false)
				if s.attachReady {
					if err := waitForGPU(); err != nil {
						errs = append(errs, err)
						s.attachReady = false
					}
				}
			}
			if !s.attachPending || !s.attachReady {
				// Commit what the hooks changed, even if there is no frame to show with it.
				commit := s.tree.commit
				if !s.attachPending {
					commit = s.tree.commitFrame
				}
				err := commit()
				s.commitPending = err != nil
				if err != nil {
					err = s.commitFailed(err)
				} else {
					g.hooks.forget(s)
					_ = s.tree.commitResult(nil)
				}
				if err != nil {
					errs = append(errs, err)
				}
				continue
			}
		}
		if err := s.commitComposition(); err != nil {
			errs = append(errs, err)
		}
	}
	g.occluded.Store(occluded)
	return errors.Join(errs...)
}
