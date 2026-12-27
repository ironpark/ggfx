// Copyright 2023 The Ebitengine Authors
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
	"math"
	"runtime"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

var (
	inputElementDescsForDX11     []_D3D11_INPUT_ELEMENT_DESC
	quadInputElementDescsForDX11 []_D3D11_INPUT_ELEMENT_DESC
)

func init() {
	for i, f := range vertexAttributeFormats() {
		inputElementDescsForDX11 = append(inputElementDescsForDX11, _D3D11_INPUT_ELEMENT_DESC{
			SemanticName:         vertexAttributeSemanticName,
			SemanticIndex:        uint32(i),
			Format:               f,
			InputSlot:            0,
			AlignedByteOffset:    _D3D11_APPEND_ALIGNED_ELEMENT,
			InputSlotClass:       _D3D11_INPUT_PER_VERTEX_DATA,
			InstanceDataStepRate: 0,
		})
	}
	for i, f := range quadAttributeFormats() {
		quadInputElementDescsForDX11 = append(quadInputElementDescsForDX11, _D3D11_INPUT_ELEMENT_DESC{
			SemanticName:         vertexAttributeSemanticName,
			SemanticIndex:        uint32(i),
			Format:               f,
			InputSlot:            0,
			AlignedByteOffset:    _D3D11_APPEND_ALIGNED_ELEMENT,
			InputSlotClass:       _D3D11_INPUT_PER_INSTANCE_DATA,
			InstanceDataStepRate: 1,
		})
	}
}

type blendStateKey struct {
	blend     graphicsdriver.Blend
	writeMask uint8
}

type rasterizerStateKey11 struct {
	cullMode  graphicsdriver.CullMode
	depthClip bool
	frontCCW  bool
}

type depthStencilStateKey11 struct {
	depthTest  graphicsdriver.DepthFunc
	depthWrite bool
}

type graphics11 struct {
	graphicsInfra *graphicsInfra

	device        *_ID3D11Device
	deviceContext *_ID3D11DeviceContext

	// surfaces are the surfaces that have a swap chain, in creation order.
	surfaces []*surface11

	// tmpSwapChains and tmpPresentSurfaces are temporary slices of the swap chains and surfaces to present.
	tmpSwapChains      []*swapChain
	tmpPresentSurfaces []*surface11

	// vertexStages are the vertex shaders and input layouts the shaders share, by texture count.
	vertexStages map[int]*vertexStage11

	// quadVertexStages are the instanced-quad vertex shaders and input layouts 2D shaders share,
	// by texture count.
	quadVertexStages map[int]*vertexStage11

	// internalConstantBuffer is the constant buffer for the internal uniform block, which every
	// shader declares the same. internalVersion is the version of the block it holds, or 0 when
	// unknown.
	internalConstantBuffer *_ID3D11Buffer
	internalVersion        uint64

	// state is the pipeline state the last draw left bound.
	state drawState11

	vertexBuffer            *_ID3D11Buffer
	vertexBufferSizeInBytes uint32

	indexBuffer            *_ID3D11Buffer
	indexBufferSizeInBytes uint32

	quadInstanceBuffer            *_ID3D11Buffer
	quadInstanceBufferSizeInBytes uint32

	// vertexBufferUse, indexBufferUse, and quadInstanceBufferUse track the bytes recent frames
	// sent, so that dynamic buffers give back room after a large batch.
	vertexBufferUse       recent.Peak
	indexBufferUse        recent.Peak
	quadInstanceBufferUse recent.Peak

	// stagingTexture is a bounded, pooled D3D11_USAGE_STAGING texture reused across ReadPixels.
	stagingTexture *_ID3D11Texture2D
	stagingW       int
	stagingH       int
	stagingWUse    recent.Peak
	stagingHUse    recent.Peak

	rasterizerState    *_ID3D11RasterizerState
	rasterizerStates   map[rasterizerStateKey11]*_ID3D11RasterizerState
	depthStencilStates map[depthStencilStateKey11]*_ID3D11DepthStencilState
	blendStates        map[blendStateKey]*_ID3D11BlendState

	clearDepthVS *_ID3D11VertexShader
	clearDepthCB *_ID3D11Buffer

	supportsDirectComposition bool

	closed bool
}

var (
	_ graphicsdriver.Graphics            = (*graphics11)(nil)
	_ graphicsdriver.MainThreadRunner    = (*graphics11)(nil)
	_ graphicsdriver.InstancedQuadDrawer = (*graphics11)(nil)
)

// drawState11 is the pipeline state the last draw bound, so that a draw sets only what changed, as
// the Metal driver's rceState does. The device context holds a reference to each bound object, so a
// pointer here cannot be reused by a new object while it is bound. The zero value means nothing is
// known; a path that binds or unbinds state behind DrawTriangles/DrawQuads' back must reset it.
type drawState11 struct {
	bound bool

	viewportWidth  int
	viewportHeight int
	rtv            *_ID3D11RenderTargetView
	dsv            *_ID3D11DepthStencilView
	srvs           [graphics.ShaderSrcImageCount]*_ID3D11ShaderResourceView

	vertexBuffer      *_ID3D11Buffer
	vertexStride      uint32
	indexBuffer       *_ID3D11Buffer
	vertexShader      *_ID3D11VertexShader
	inputLayout       *_ID3D11InputLayout
	pixelShader       *_ID3D11PixelShader
	internalCB        *_ID3D11Buffer
	psUserCB          *_ID3D11Buffer
	vsUserCB          *_ID3D11Buffer
	blendState        *_ID3D11BlendState
	rasterizerState   *_ID3D11RasterizerState
	depthStencilState *_ID3D11DepthStencilState
	scissor           _D3D11_RECT
	scissorValid      bool
}

// surface11 is the swap chain on one window.
type surface11 struct {
	// compositionHost holds the window's DirectComposition tree, if any, and gives the surface the
	// underlay capabilities.
	compositionHost

	graphics *graphics11
	window   windows.HWND

	// swapChain is nil until the first screen image is created.
	swapChain   *swapChain
	screenImage *image11

	// drawn reports whether the screen image was drawn to since the previous present.
	drawn bool
}

func newGraphics11(useWARP bool, useDebugLayer bool) (gr11 *graphics11, ferr error) {
	g := &graphics11{}

	driverType := _D3D_DRIVER_TYPE_HARDWARE
	if useWARP {
		driverType = _D3D_DRIVER_TYPE_WARP
	}

	var flags _D3D11_CREATE_DEVICE_FLAG
	if useDebugLayer {
		flags |= _D3D11_CREATE_DEVICE_DEBUG
	}

	// Avoid _D3D_FEATURE_LEVEL_11_1 as DirectX 11.0 doesn't recognize this.
	// Avoid _D3D_FEATURE_LEVEL_9_* for some shaders features (#1431).
	// Shader model 5.0 needs feature level 11.0.
	featureLevels := []_D3D_FEATURE_LEVEL{
		_D3D_FEATURE_LEVEL_11_0,
	}

	// Apparently, adapter must be nil if the driver type is not unknown. This is not documented explicitly.
	// https://learn.microsoft.com/en-us/windows/win32/api/d3d11/nf-d3d11-d3d11createdevice
	d, _, ctx, err := _D3D11CreateDevice(nil, driverType, 0, uint32(flags), featureLevels, true, true)
	if err != nil {
		return nil, err
	}
	g.device = (*_ID3D11Device)(d)
	defer func() {
		if ferr != nil {
			g.device.Release()
			g.device = nil
		}
	}()
	g.deviceContext = (*_ID3D11DeviceContext)(ctx)
	defer func() {
		if ferr != nil {
			g.deviceContext.Release()
			g.deviceContext = nil
		}
	}()

	// Get IDXGIFactory from the current device and use it, instead of CreateDXGIFactory.
	// Or, MakeWindowAssociation doesn't work well (#2661).
	dd, err := g.device.QueryInterface(&_IID_IDXGIDevice)
	if err != nil {
		return nil, err
	}
	dxgiDevice := (*_IDXGIDevice)(dd)
	defer dxgiDevice.Release()

	dxgiAdapter, err := dxgiDevice.GetAdapter()
	if err != nil {
		return nil, err
	}
	defer dxgiAdapter.Release()

	df, err := dxgiAdapter.GetParent(&_IID_IDXGIFactory)
	if err != nil {
		return nil, err
	}
	dxgiFactory := (*_IDXGIFactory)(df)

	gi, err := newGraphicsInfra(dxgiFactory)
	if err != nil {
		return nil, err
	}
	g.graphicsInfra = gi
	defer func() {
		if ferr != nil {
			g.graphicsInfra.release()
			g.graphicsInfra = nil
		}
	}()
	g.supportsDirectComposition = g.graphicsInfra.supportsComposition(unsafe.Pointer(g.device))

	g.deviceContext.IASetPrimitiveTopology(_D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST)

	// Set the rasterizer state.
	if g.rasterizerState == nil {
		rs, err := g.device.CreateRasterizerState(&_D3D11_RASTERIZER_DESC{
			FillMode:              _D3D11_FILL_SOLID,
			CullMode:              _D3D11_CULL_NONE,
			FrontCounterClockwise: 0,
			DepthBias:             0,
			DepthBiasClamp:        0,
			SlopeScaledDepthBias:  0,
			DepthClipEnable:       0,
			ScissorEnable:         1,
			MultisampleEnable:     0,
			AntialiasedLineEnable: 0,
		})
		if err != nil {
			return nil, err
		}
		g.rasterizerState = rs
		defer func() {
			if ferr != nil {
				g.rasterizerState.Release()
				g.rasterizerState = nil
			}
		}()
	}
	g.deviceContext.RSSetState(g.rasterizerState)

	return g, nil
}

func (g *graphics11) Initialize() error {
	return nil
}

func (g *graphics11) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            g.MaxImageSize(),
		FlipsY:                  g.FlipsY(),
		ClipSpaceDepthZeroToOne: g.ClipSpaceDepthZeroToOne(),
		NeedsClearingScreen:     g.NeedsClearingScreen(),
		SupportsA8:              g.SupportsPixelFormat(graphicsdriver.PixelFormatA8),
		Supports3D:              true,
		SupportsInstancedQuads:  true,
	}
}

// waitForGPUIdle inserts a D3D11_QUERY_EVENT marker, flushes the immediate context, and waits
// until the GPU signals completion of all previously submitted commands.
func (g *graphics11) waitForGPUIdle() error {
	if g.device == nil || g.deviceContext == nil {
		return nil
	}
	q, err := g.device.CreateQuery(&_D3D11_QUERY_DESC{
		Query: _D3D11_QUERY_EVENT,
	})
	if err != nil {
		return err
	}
	defer q.Release()

	g.deviceContext.End(unsafe.Pointer(q))
	g.deviceContext.Flush()

	var done uint32
	for spin := 0; ; spin++ {
		ready, err := g.deviceContext.GetData(unsafe.Pointer(q), unsafe.Pointer(&done), uint32(unsafe.Sizeof(done)), 0)
		if err != nil {
			return err
		}
		if ready {
			if done != 0 {
				return nil
			}
			if reason := g.device.GetDeviceRemovedReason(); reason != nil {
				return reason
			}
			return errors.New("directx: ID3D11DeviceContext::GetData returned FALSE for event query")
		}
		if spin < 8 {
			runtime.Gosched()
		} else {
			if reason := g.device.GetDeviceRemovedReason(); reason != nil {
				return reason
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// Trim waits for GPU work to complete, releases idle dynamic buffers, and schedules oversized
// DirectComposition swap chains to shrink before the next draw to their screens (see
// beginSurfaceDraw). Must be called on the render thread outside a frame.
func (g *graphics11) Trim() error {
	if g.closed || g.device == nil {
		return nil
	}
	if err := g.waitForGPUIdle(); err != nil {
		return err
	}
	if g.deviceContext != nil {
		// Unbind dynamic buffers and pipeline state before releasing them so the immediate context
		// drops its internal COM references, then restore the fixed triangle-list topology.
		g.deviceContext.ClearState()
		g.deviceContext.IASetPrimitiveTopology(_D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST)
	}
	if g.vertexBuffer != nil {
		g.vertexBuffer.Release()
		g.vertexBuffer = nil
		g.vertexBufferSizeInBytes = 0
	}
	if g.indexBuffer != nil {
		g.indexBuffer.Release()
		g.indexBuffer = nil
		g.indexBufferSizeInBytes = 0
	}
	if g.quadInstanceBuffer != nil {
		g.quadInstanceBuffer.Release()
		g.quadInstanceBuffer = nil
		g.quadInstanceBufferSizeInBytes = 0
	}
	g.releaseStagingTexture()
	g.vertexBufferUse = recent.Peak{}
	g.indexBufferUse = recent.Peak{}
	g.quadInstanceBufferUse = recent.Peak{}
	g.state = drawState11{}
	if g.deviceContext != nil {
		g.deviceContext.Flush()
	}

	for _, s := range g.surfaces {
		if s.swapChain != nil {
			s.swapChain.releaseSpare()
		}
		if s.swapChain != nil && s.screenImage != nil {
			s.swapChain.requestShrinkIfOversized(s.screenImage.width, s.screenImage.height)
		}
	}
	return nil
}

// Close flushes the device context and releases all Direct3D 11 and DXGI resources idempotently.
func (g *graphics11) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true

	for _, s := range slices.Clone(g.surfaces) {
		s.Dispose()
	}
	g.surfaces = nil
	g.tmpSwapChains = nil
	g.tmpPresentSurfaces = nil

	if g.deviceContext != nil {
		g.deviceContext.ClearState()
		g.deviceContext.Flush()
	}
	g.state = drawState11{}

	if g.vertexBuffer != nil {
		g.vertexBuffer.Release()
		g.vertexBuffer = nil
		g.vertexBufferSizeInBytes = 0
	}
	if g.indexBuffer != nil {
		g.indexBuffer.Release()
		g.indexBuffer = nil
		g.indexBufferSizeInBytes = 0
	}
	if g.quadInstanceBuffer != nil {
		g.quadInstanceBuffer.Release()
		g.quadInstanceBuffer = nil
		g.quadInstanceBufferSizeInBytes = 0
	}
	g.releaseStagingTexture()
	if g.internalConstantBuffer != nil {
		g.internalConstantBuffer.Release()
		g.internalConstantBuffer = nil
		g.internalVersion = 0
	}
	if g.clearDepthVS != nil {
		g.clearDepthVS.Release()
		g.clearDepthVS = nil
	}
	if g.clearDepthCB != nil {
		g.clearDepthCB.Release()
		g.clearDepthCB = nil
	}
	for k, vs := range g.vertexStages {
		if vs != nil {
			if vs.vertexShader != nil {
				vs.vertexShader.Release()
			}
			if vs.inputLayout != nil {
				vs.inputLayout.Release()
			}
		}
		delete(g.vertexStages, k)
	}
	g.vertexStages = nil
	for k, vs := range g.quadVertexStages {
		if vs != nil {
			if vs.vertexShader != nil {
				vs.vertexShader.Release()
			}
			if vs.inputLayout != nil {
				vs.inputLayout.Release()
			}
		}
		delete(g.quadVertexStages, k)
	}
	g.quadVertexStages = nil
	if g.rasterizerState != nil {
		g.rasterizerState.Release()
		g.rasterizerState = nil
	}
	for k, rs := range g.rasterizerStates {
		if rs != nil {
			rs.Release()
		}
		delete(g.rasterizerStates, k)
	}
	g.rasterizerStates = nil
	for k, dss := range g.depthStencilStates {
		if dss != nil {
			dss.Release()
		}
		delete(g.depthStencilStates, k)
	}
	g.depthStencilStates = nil
	for k, bs := range g.blendStates {
		if bs != nil {
			bs.Release()
		}
		delete(g.blendStates, k)
	}
	g.blendStates = nil

	if g.deviceContext != nil {
		g.deviceContext.Release()
		g.deviceContext = nil
	}
	if g.device != nil {
		g.device.Release()
		g.device = nil
	}
	if g.graphicsInfra != nil {
		g.graphicsInfra.release()
		g.graphicsInfra = nil
	}
	return nil
}

func (g *graphics11) ColorSpace() color.ColorSpace {
	return color.ColorSpaceSRGB
}

func (g *graphics11) Begin() error {
	// A DirectComposition swap chain that Trim asked to shrink is resized only before the next draw
	// to its screen (see beginSurfaceDraw), not here for every surface.
	return nil
}

// beginSurfaceDraw records a draw to s's screen. The first draw since the last present reallocates
// s's swap chain first, if Trim asked to shrink its oversized buffers or a failed resize left the
// screen without its back buffer; s is marked drawn, and so presented at the end of the frame, only
// if that succeeds.
//
// The reallocation is done here rather than at Begin, for every surface: ResizeBuffers discards the
// contents of the back buffers, and a surface that the frame does not draw is not presented, so the
// window would show the undefined contents of the resized buffers. A surface drawn here is
// presented at the end of the frame, and the frame draws all of its screen, as the driver does not
// keep the last frame (NeedsClearingScreen). A surface already drawn since its last present, by an
// earlier intermediate flush, keeps its buffers until the next frame that draws it first.
func (g *graphics11) beginSurfaceDraw(s *surface11) error {
	if s.drawn {
		return nil
	}
	s.swapChain.beginFrame()
	if s.swapChain.reallocRequested() || s.screenImage.texture == nil {
		w, h := s.screenImage.width, s.screenImage.height
		// Release every reference to the back buffer, including the render target binding,
		// before ResizeBuffers. D3D11 releases objects lazily until Flush.
		s.screenImage.disposeBuffers()
		g.deviceContext.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
		g.deviceContext.Flush()
		g.state = drawState11{}
		if err := s.swapChain.resize(w, h); err != nil {
			return err
		}
		t, err := s.swapChain.getBuffer(0, &_IID_ID3D11Texture2D)
		if err != nil {
			return err
		}
		s.screenImage.texture = (*_ID3D11Texture2D)(t)
		s.swapChain.shrinkRequested = false
	} else if s.swapChain.detachRequested() && s.swapChain.detach() == nil {
		// If no other swap chain can be created, the frame is drawn to the shown one all the same,
		// and its present comes as close to the hook as possible.
		s.screenImage.disposeBuffers()
		g.deviceContext.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
		g.state = drawState11{}
		t, err := s.swapChain.getBuffer(0, &_IID_ID3D11Texture2D)
		if err != nil {
			return err
		}
		s.screenImage.texture = (*_ID3D11Texture2D)(t)
	}
	s.swapChain.frameBegun()
	s.drawn = true
	return nil
}

// IsOccluded reports whether the screen is invisible: whether none of the windows presented at the
// last present was visible.
func (g *graphics11) IsOccluded() bool {
	if g.graphicsInfra == nil {
		return false
	}
	return g.graphicsInfra.occluded.Load()
}

// SetMainThreadRunner implements graphicsdriver.MainThreadRunner. f runs the hooks of
// SyncNextPresent.
func (g *graphics11) SetMainThreadRunner(f func(func())) {
	g.graphicsInfra.hooks.setRunner(f)
}

func (g *graphics11) End(mode graphicsdriver.FlushMode) (ferr error) {
	if mode != graphicsdriver.FlushModeIntermediate {
		g.trimStagingTexture()
	}
	if mode != graphicsdriver.FlushModePresent {
		return nil
	}

	g.graphicsInfra.hooks.beginPresent()
	defer func() {
		if err := g.graphicsInfra.hooks.endPresent(); err != nil {
			ferr = errors.Join(ferr, err)
		}
	}()

	// Present every surface drawn since the previous present. A surface that was not drawn keeps
	// showing its previous frame.
	swapChains := g.tmpSwapChains[:0]
	surfaces := g.tmpPresentSurfaces[:0]
	for _, s := range g.surfaces {
		if !s.drawn || s.screenImage == nil || s.screenImage.texture == nil {
			continue
		}
		swapChains = append(swapChains, s.swapChain)
		surfaces = append(surfaces, s)
	}
	err := g.graphicsInfra.present(swapChains, func(i int) error {
		surfaces[i].drawn = false
		return nil
	}, g.waitForGPUIdle)
	// A flip-model present unbinds the back buffer from the pipeline.
	g.state = drawState11{}
	clear(swapChains)
	g.tmpSwapChains = swapChains[:0]
	clear(surfaces)
	g.tmpPresentSurfaces = surfaces[:0]
	if err != nil {
		return err
	}

	return nil
}

// NewSurface records the window. Its swap chain is created with the first screen image, on the
// rendering thread.
func (g *graphics11) NewSurface(desc graphicsdriver.SurfaceDescriptor) (graphicsdriver.Surface, error) {
	w, err := hwndFromDescriptor(desc)
	if err != nil {
		return nil, err
	}
	tree, err := newSurfaceDCompTree(w)
	if err != nil {
		return nil, err
	}
	return &surface11{
		compositionHost: compositionHost{tree: tree, hooks: &g.graphicsInfra.hooks},
		graphics:        g,
		window:          w,
	}, nil
}

func (s *surface11) NewScreenImage(width, height int) (graphicsdriver.Image, error) {
	return s.graphics.newScreenImage(s, width, height)
}

// FlipsY reports true: a back buffer's rows go down from clip-space Y = 1.
func (s *surface11) FlipsY() bool { return true }

// Dispose releases the swap chain. Dispose is called on the rendering thread.
func (s *surface11) Dispose() {
	g := s.graphics
	g.surfaces = slices.DeleteFunc(g.surfaces, func(t *surface11) bool { return t == s })

	if s.screenImage != nil {
		// Release the references to the swap chain's buffer. The image itself stays until its owner
		// disposes it.
		s.screenImage.disposeBuffers()
		s.screenImage.surface = nil
		s.screenImage = nil
	}
	if s.swapChain != nil {
		// Unbind the render target that might still be the swap chain's buffer. Direct3D 11 destroys
		// a swap chain lazily, so flush the device context to destroy it now.
		g.deviceContext.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
		g.state = drawState11{}
		s.swapChain.release()
		s.swapChain = nil
		g.deviceContext.Flush()
	}
	s.releaseTree()
	s.drawn = false
}

// SupportsDirectComposition reports whether this driver can present through DirectComposition.
// It must be called before the window is created, as it decides whether the window can be created
// without a redirection surface.
func (g *graphics11) SupportsDirectComposition() bool {
	return g.supportsDirectComposition
}

func (g *graphics11) SetVertices(vertices []float32, indices []uint32) error {
	if len(vertices) == 0 || len(indices) == 0 {
		return nil
	}
	// The buffers are mapped with WRITE_DISCARD, so replacing one does not wait for the GPU.
	if size := uint32(g.vertexBufferUse.Capacity(int(g.vertexBufferSizeInBytes), len(vertices)*int(unsafe.Sizeof(float32(0))), graphicsdriver.MinVertexBufferBytes)); g.vertexBuffer == nil || g.vertexBufferSizeInBytes != size {
		if g.vertexBuffer != nil {
			if g.state.vertexBuffer == g.vertexBuffer {
				g.state.vertexBuffer = nil
				g.state.vertexStride = 0
			}
			g.vertexBuffer.Release()
			g.vertexBuffer = nil
			g.vertexBufferSizeInBytes = 0
		}
		b, err := g.device.CreateBuffer(&_D3D11_BUFFER_DESC{
			ByteWidth:      size,
			Usage:          _D3D11_USAGE_DYNAMIC,
			BindFlags:      uint32(_D3D11_BIND_VERTEX_BUFFER),
			CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_WRITE),
		}, nil)
		if err != nil {
			return err
		}
		g.vertexBuffer = b
		g.vertexBufferSizeInBytes = size
	}
	if size := uint32(g.indexBufferUse.Capacity(int(g.indexBufferSizeInBytes), len(indices)*int(unsafe.Sizeof(uint32(0))), graphicsdriver.MinVertexBufferBytes)); g.indexBuffer == nil || g.indexBufferSizeInBytes != size {
		if g.indexBuffer != nil {
			if g.state.indexBuffer == g.indexBuffer {
				g.state.indexBuffer = nil
			}
			g.indexBuffer.Release()
			g.indexBuffer = nil
			g.indexBufferSizeInBytes = 0
		}
		b, err := g.device.CreateBuffer(&_D3D11_BUFFER_DESC{
			ByteWidth:      size,
			Usage:          _D3D11_USAGE_DYNAMIC,
			BindFlags:      uint32(_D3D11_BIND_INDEX_BUFFER),
			CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_WRITE),
		}, nil)
		if err != nil {
			return err
		}
		g.indexBuffer = b
		g.indexBufferSizeInBytes = size
	}

	// Copy the vertices data.
	{
		var mapped _D3D11_MAPPED_SUBRESOURCE
		if err := g.deviceContext.Map(unsafe.Pointer(g.vertexBuffer), 0, _D3D11_MAP_WRITE_DISCARD, 0, &mapped); err != nil {
			return err
		}
		copy(unsafe.Slice((*float32)(mapped.pData), len(vertices)), vertices)
		g.deviceContext.Unmap(unsafe.Pointer(g.vertexBuffer), 0)
	}

	// Copy the indices data.
	{
		var mapped _D3D11_MAPPED_SUBRESOURCE
		if err := g.deviceContext.Map(unsafe.Pointer(g.indexBuffer), 0, _D3D11_MAP_WRITE_DISCARD, 0, &mapped); err != nil {
			return err
		}
		copy(unsafe.Slice((*uint32)(mapped.pData), len(indices)), indices)
		g.deviceContext.Unmap(unsafe.Pointer(g.indexBuffer), 0)
	}

	return nil
}

// SetQuadInstances implements graphicsdriver.InstancedQuadDrawer.
func (g *graphics11) SetQuadInstances(quads []graphics.QuadInstance) error {
	if len(quads) == 0 {
		return nil
	}
	byteLen := uint64(len(quads)) * graphics.QuadInstanceBytes
	if byteLen > math.MaxUint32 || byteLen > uint64(math.MaxInt) {
		return fmt.Errorf("directx: SetQuadInstances byte length %d exceeds limit", byteLen)
	}
	capBytes := g.quadInstanceBufferUse.Capacity(int(g.quadInstanceBufferSizeInBytes), int(byteLen), graphicsdriver.MinVertexBufferBytes)
	var size uint32
	if uint64(capBytes) > math.MaxUint32 {
		size = math.MaxUint32
	} else {
		size = uint32(capBytes)
	}
	if g.quadInstanceBuffer == nil || g.quadInstanceBufferSizeInBytes != size {
		if g.quadInstanceBuffer != nil {
			if g.state.vertexBuffer == g.quadInstanceBuffer {
				g.state.vertexBuffer = nil
				g.state.vertexStride = 0
			}
			g.quadInstanceBuffer.Release()
			g.quadInstanceBuffer = nil
			g.quadInstanceBufferSizeInBytes = 0
		}
		b, err := g.device.CreateBuffer(&_D3D11_BUFFER_DESC{
			ByteWidth:      size,
			Usage:          _D3D11_USAGE_DYNAMIC,
			BindFlags:      uint32(_D3D11_BIND_VERTEX_BUFFER),
			CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_WRITE),
		}, nil)
		if err != nil {
			return err
		}
		g.quadInstanceBuffer = b
		g.quadInstanceBufferSizeInBytes = size
	}

	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := g.deviceContext.Map(unsafe.Pointer(g.quadInstanceBuffer), 0, _D3D11_MAP_WRITE_DISCARD, 0, &mapped); err != nil {
		return err
	}
	copy(unsafe.Slice((*graphics.QuadInstance)(mapped.pData), len(quads)), quads)
	g.deviceContext.Unmap(unsafe.Pointer(g.quadInstanceBuffer), 0)
	return nil
}

func (g *graphics11) createStagingTexture(w, h int) (*_ID3D11Texture2D, error) {
	return g.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:     uint32(w),
		Height:    uint32(h),
		MipLevels: 1,
		ArraySize: 1,
		Format:    _DXGI_FORMAT_R8G8B8A8_UNORM,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Usage:          _D3D11_USAGE_STAGING,
		BindFlags:      0,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
		MiscFlags:      0,
	}, nil)
}

// acquireStagingTexture returns a D3D11_USAGE_STAGING texture of at least w x h RGBA8 pixels for
// ReadPixels. When oneOff is true, the caller owns the returned texture and must Release it.
func (g *graphics11) acquireStagingTexture(w, h int) (tex *_ID3D11Texture2D, oneOff bool, err error) {
	targetW, targetH, poolable := stagingDimensions(g.stagingW, g.stagingH, w, h)
	if !poolable {
		tex, err = g.createStagingTexture(w, h)
		if err != nil {
			return nil, false, err
		}
		return tex, true, nil
	}
	g.stagingWUse.ObserveNow(w)
	g.stagingHUse.ObserveNow(h)
	if g.stagingTexture != nil && g.stagingW == targetW && g.stagingH == targetH {
		return g.stagingTexture, false, nil
	}
	if g.stagingTexture != nil {
		g.stagingTexture.Release()
		g.stagingTexture = nil
		g.stagingW = 0
		g.stagingH = 0
	}
	tex, err = g.createStagingTexture(targetW, targetH)
	if err != nil {
		return nil, false, err
	}
	g.stagingTexture = tex
	g.stagingW = targetW
	g.stagingH = targetH
	return tex, false, nil
}

func (g *graphics11) releaseStagingTexture() {
	if g.stagingTexture != nil {
		g.stagingTexture.Release()
		g.stagingTexture = nil
	}
	g.stagingW = 0
	g.stagingH = 0
	g.stagingWUse = recent.Peak{}
	g.stagingHUse = recent.Peak{}
}

func (g *graphics11) trimStagingTexture() {
	if g.stagingTexture == nil {
		return
	}
	if shouldTrimStaging(g.stagingW, g.stagingH, &g.stagingWUse, &g.stagingHUse) {
		g.releaseStagingTexture()
	}
}

// SupportsPixelFormat reports only PixelFormatRGBA8: Direct3D 11 cannot swizzle a texture's
// components, which PixelFormatA8 needs.
func (g *graphics11) SupportsPixelFormat(format graphicsdriver.PixelFormat) bool {
	return format == graphicsdriver.PixelFormatRGBA8
}

func (g *graphics11) NewImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, false)
}

func (g *graphics11) NewDepthImage(width, height int, format graphicsdriver.PixelFormat) (graphicsdriver.Image, error) {
	return g.newImage(width, height, format, true)
}

func (g *graphics11) newImage(width, height int, format graphicsdriver.PixelFormat, withDepth bool) (graphicsdriver.Image, error) {
	graphicsdriver.CheckSize("directx", width, height, g.MaxImageSize())
	if format != graphicsdriver.PixelFormatRGBA8 {
		return nil, fmt.Errorf("directx: unsupported pixel format %s", format)
	}
	iw := uint32(graphics.InternalImageSize(width))
	ih := uint32(graphics.InternalImageSize(height))
	t, err := g.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:     iw,
		Height:    ih,
		MipLevels: 1, // 0 doesn't work when shrinking the image.
		ArraySize: 1,
		Format:    _DXGI_FORMAT_R8G8B8A8_UNORM,
		SampleDesc: _DXGI_SAMPLE_DESC{
			Count:   1,
			Quality: 0,
		},
		Usage:          _D3D11_USAGE_DEFAULT,
		BindFlags:      uint32(_D3D11_BIND_SHADER_RESOURCE | _D3D11_BIND_RENDER_TARGET),
		CPUAccessFlags: 0,
		MiscFlags:      0,
	}, nil)
	if err != nil {
		return nil, err
	}

	i := &image11{
		graphics: g,
		width:    width,
		height:   height,
		texture:  t,
	}
	if withDepth {
		dt, err := g.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
			Width:     iw,
			Height:    ih,
			MipLevels: 1,
			ArraySize: 1,
			Format:    _DXGI_FORMAT_D32_FLOAT,
			SampleDesc: _DXGI_SAMPLE_DESC{
				Count:   1,
				Quality: 0,
			},
			Usage:     _D3D11_USAGE_DEFAULT,
			BindFlags: uint32(_D3D11_BIND_DEPTH_STENCIL),
		}, nil)
		if err != nil {
			t.Release()
			return nil, err
		}
		dsv, err := g.device.CreateDepthStencilView(unsafe.Pointer(dt), nil)
		if err != nil {
			dt.Release()
			t.Release()
			return nil, err
		}
		g.deviceContext.ClearDepthStencilView(dsv, uint8(_D3D11_CLEAR_DEPTH), 1.0, 0)
		i.depthTexture = dt
		i.depthStencilView = dsv
	}
	return i, nil
}

func (g *graphics11) newScreenImage(s *surface11, width, height int) (graphicsdriver.Image, error) {
	if s.screenImage != nil {
		// Dispose the screen image, so that no reference to the swap chain's buffer remains before
		// ResizeBuffers.
		s.screenImage.Dispose()
		s.screenImage = nil
	}
	s.drawn = false

	if s.swapChain == nil {
		sc, err := g.graphicsInfra.newSwapChain(width, height, unsafe.Pointer(g.device), s.window, s.tree)
		if err != nil {
			return nil, err
		}
		s.swapChain = sc
		g.surfaces = append(g.surfaces, s)
	} else if !s.swapChain.canReuseBuffers(width, height) {
		// Resize the swap chain now, before this frame renders the screen, so that the frame renders
		// and presents at the new size. Presenting a stale-size buffer while the window is already at
		// the new size makes the compositor scale it for a moment (#3477).
		//
		// The render target might still be the old screen image's buffer, and D3D11 releases
		// references lazily until Flush.
		g.deviceContext.OMSetRenderTargets([]*_ID3D11RenderTargetView{nil}, nil)
		g.deviceContext.Flush()
		g.state = drawState11{}
		if err := s.swapChain.resize(width, height); err != nil {
			return nil, err
		}
	}

	t, err := s.swapChain.getBuffer(0, &_IID_ID3D11Texture2D)
	if err != nil {
		return nil, err
	}
	s.swapChain.shrinkRequested = false

	i := &image11{
		graphics: g,
		width:    width,
		height:   height,
		screen:   true,
		surface:  s,
		texture:  (*_ID3D11Texture2D)(t),
	}
	s.screenImage = i
	return i, nil
}

func (g *graphics11) NeedsClearingScreen() bool {
	// TODO: Confirm this is really true.
	return true
}

// MaxImageSize returns D3D11_REQ_TEXTURE2D_U_OR_V_DIMENSION: newGraphics11 requests feature level
// 11_0 only, so the device has it.
func (g *graphics11) MaxImageSize() int {
	return 16384
}

func (g *graphics11) NewShader(desc *graphicsdriver.ShaderDescriptor) (_ graphicsdriver.Shader, ferr error) {
	psh, err := compileShader(desc)
	if err != nil {
		return nil, err
	}
	defer func() {
		if ferr != nil {
			psh.Release()
		}
	}()
	var vs *vertexStage11
	var ownsVS bool
	if desc.Is3D {
		vs, err = g.newVertexStage3D(desc)
		ownsVS = true
	} else {
		vs, err = g.vertexStage(desc)
	}
	if err != nil {
		return nil, err
	}

	s := &shader11{
		graphics:               g,
		textureCount:           desc.TextureCount,
		userConstantBufferSize: userConstantBufferSize(desc),
		pixelShaderBlob:        psh,
		is3D:                   desc.Is3D,
		vertexStage:            vs,
		ownsVertexStage:        ownsVS,
	}
	return s, nil
}

// FlipsY reports true: a texture's rows go down from clip-space Y = 1.
func (g *graphics11) FlipsY() bool {
	return true
}

// ClipSpaceDepthZeroToOne reports true: Direct3D clip-space Z is [0, 1].
func (g *graphics11) ClipSpaceDepthZeroToOne() bool {
	return true
}

// prepareDraw binds all pipeline state, render targets, shader resources, constant buffers, and IA
// buffers for a DrawTriangles or DrawQuads call, uploading changed uniform blocks.
func (g *graphics11) prepareDraw(
	dst *image11,
	srcImages [graphics.ShaderSrcImageCount]graphicsdriver.Image,
	shader *shader11,
	vs *vertexStage11,
	vb *_ID3D11Buffer,
	vbStride uint32,
	ib *_ID3D11Buffer,
	blend graphicsdriver.Blend,
	renderState graphicsdriver.RenderState,
	uniforms []uint32,
	versions graphicsdriver.UniformVersions,
) error {
	if dst.surface != nil {
		if err := g.beginSurfaceDraw(dst.surface); err != nil {
			return err
		}
	}
	var srcs [graphics.ShaderSrcImageCount]*image11
	var srvs [graphics.ShaderSrcImageCount]*_ID3D11ShaderResourceView
	for i, src := range srcImages {
		if src == nil {
			continue
		}
		img := src.(*image11)
		srcs[i] = img
		srv, err := img.getShaderResourceView()
		if err != nil {
			return err
		}
		srvs[i] = srv
	}
	rtv, err := dst.ensureRenderTargetView()
	if err != nil {
		return err
	}

	ps, err := shader.ensurePixelShader()
	if err != nil {
		return err
	}
	userCB, err := shader.ensureUserConstantBuffer()
	if err != nil {
		return err
	}
	if g.internalConstantBuffer == nil {
		cb, err := g.newConstantBuffer(internalConstantBufferSize)
		if err != nil {
			return err
		}
		g.internalConstantBuffer = cb
	}
	bs, err := g.blendState(blend)
	if err != nil {
		return err
	}
	effDepth := renderState
	if dst.depthStencilView == nil {
		effDepth.DepthTest = graphicsdriver.DepthNone
		effDepth.DepthWrite = false
	}
	depthClip := shader.is3D || effDepth.DepthTest != graphicsdriver.DepthNone || effDepth.DepthWrite
	rs, err := g.rasterizerStateFor(rasterizerStateKey11{cullMode: renderState.CullMode, depthClip: depthClip, frontCCW: shader.is3D})
	if err != nil {
		return err
	}
	dss, err := g.depthStencilStateFor(depthStencilStateKey11{depthTest: effDepth.DepthTest, depthWrite: effDepth.DepthWrite})
	if err != nil {
		return err
	}

	// Bind only what differs from the last draw. Nothing below fails, so st matches the device
	// context once it is done.
	st := &g.state
	known := st.bound
	ctx := g.deviceContext

	if !known || st.rtv != rtv || st.dsv != dst.depthStencilView {
		// Direct3D 11 unbinds a shader input whose resource becomes the render target. Unbind the
		// inputs first when dst is one of them, so that the runtime changes nothing behind st and the
		// debug layer does not warn. With nothing known, unbind them as well.
		if !known || (dst.shaderResourceView != nil && slices.Contains(st.srvs[:], dst.shaderResourceView)) {
			st.srvs = [graphics.ShaderSrcImageCount]*_ID3D11ShaderResourceView{}
			ctx.PSSetShaderResources(0, st.srvs[:])
		}
		ctx.OMSetRenderTargets([]*_ID3D11RenderTargetView{rtv}, dst.depthStencilView)
		st.rtv = rtv
		st.dsv = dst.depthStencilView
	}
	if !known || st.srvs != srvs {
		ctx.PSSetShaderResources(0, srvs[:])
		st.srvs = srvs
	}

	if w, h := dst.internalSize(); !known || st.viewportWidth != w || st.viewportHeight != h {
		ctx.RSSetViewports([]_D3D11_VIEWPORT{
			{
				TopLeftX: 0,
				TopLeftY: 0,
				Width:    float32(w),
				Height:   float32(h),
				MinDepth: 0,
				MaxDepth: 1,
			},
		})
		st.viewportWidth, st.viewportHeight = w, h
	}

	if vb != nil && (!known || st.vertexBuffer != vb || st.vertexStride != vbStride) {
		ctx.IASetVertexBuffers(0, []*_ID3D11Buffer{vb}, []uint32{vbStride}, []uint32{0})
		st.vertexBuffer = vb
		st.vertexStride = vbStride
	}
	if ib != nil && (!known || st.indexBuffer != ib) {
		ctx.IASetIndexBuffer(ib, _DXGI_FORMAT_R32_UINT, 0)
		st.indexBuffer = ib
	}

	if !known || st.vertexShader != vs.vertexShader || st.inputLayout != vs.inputLayout {
		ctx.VSSetShader(vs.vertexShader, nil)
		ctx.IASetInputLayout(vs.inputLayout)
		st.vertexShader = vs.vertexShader
		st.inputLayout = vs.inputLayout
	}
	if !known || st.pixelShader != ps {
		ctx.PSSetShader(ps, nil)
		st.pixelShader = ps
	}

	// Track slot 0 (internal CB) and slot 1 (user CB for PS and 3D VS) independently so alternating
	// between built-in shaders (userCB == nil) and custom shaders does not rebind unchanged slots.
	if !known || st.internalCB != g.internalConstantBuffer {
		cbs := [1]*_ID3D11Buffer{g.internalConstantBuffer}
		ctx.VSSetConstantBuffers(0, cbs[:])
		ctx.PSSetConstantBuffers(0, cbs[:])
		st.internalCB = g.internalConstantBuffer
	}
	if userCB != nil {
		if !known || st.psUserCB != userCB {
			cbs := [1]*_ID3D11Buffer{userCB}
			ctx.PSSetConstantBuffers(1, cbs[:])
			st.psUserCB = userCB
		}
		if shader.is3D && (!known || st.vsUserCB != userCB) {
			cbs := [1]*_ID3D11Buffer{userCB}
			ctx.VSSetConstantBuffers(1, cbs[:])
			st.vsUserCB = userCB
		}
	}

	if !known || st.blendState != bs {
		ctx.OMSetBlendState(bs, nil, 0xffffffff)
		st.blendState = bs
	}
	if !known || st.rasterizerState != rs {
		ctx.RSSetState(rs)
		st.rasterizerState = rs
	}
	if !known || st.depthStencilState != dss {
		ctx.OMSetDepthStencilState(dss, 0)
		st.depthStencilState = dss
	}

	// When a source is the destination itself, the runtime leaves that input unbound, which st does
	// not record. Forget st then.
	st.bound = !slices.Contains(srcs[:], dst)

	// The internal uniform block comes first, then the user's block. Both are already laid out as
	// the shader expects, the projection flipped for Direct3D's render targets (see FlipsY).
	if err := g.uploadConstantBuffer(g.internalConstantBuffer, uniforms[:graphics.PreservedUniformDwordCount], versions.Internal, &g.internalVersion); err != nil {
		return err
	}
	if userCB != nil {
		if err := g.uploadConstantBuffer(userCB, uniforms[graphics.PreservedUniformDwordCount:], versions.User, &shader.userVersion); err != nil {
			return err
		}
	}

	return nil
}

func (g *graphics11) DrawTriangles(dstImage graphicsdriver.Image, srcImages [graphics.ShaderSrcImageCount]graphicsdriver.Image, shaderImpl graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	dst := dstImage.(*image11)
	shader := shaderImpl.(*shader11)
	const vertexStride = graphics.VertexFloatCount * uint32(unsafe.Sizeof(float32(0)))
	if err := g.prepareDraw(dst, srcImages, shader, shader.vertexStage, g.vertexBuffer, vertexStride, g.indexBuffer, blend, renderState, uniforms, versions); err != nil {
		return err
	}

	st := &g.state
	ctx := g.deviceContext
	for _, dstRegion := range dstRegions {
		r := _D3D11_RECT{
			left:   int32(dstRegion.Region.Min.X),
			top:    int32(dstRegion.Region.Min.Y),
			right:  int32(dstRegion.Region.Max.X),
			bottom: int32(dstRegion.Region.Max.Y),
		}
		if !st.scissorValid || st.scissor != r {
			ctx.RSSetScissorRects([]_D3D11_RECT{r})
			st.scissor = r
			st.scissorValid = true
		}
		ctx.DrawIndexed(uint32(dstRegion.IndexCount), uint32(indexOffset), 0)
		indexOffset += dstRegion.IndexCount
	}

	return nil
}

// DrawQuads implements graphicsdriver.InstancedQuadDrawer.
func (g *graphics11) DrawQuads(dstImage graphicsdriver.Image, srcImages [graphics.ShaderSrcImageCount]graphicsdriver.Image, shaderImpl graphicsdriver.Shader, dstRegions []graphicsdriver.QuadDstRegion, quadOffset int, blend graphicsdriver.Blend, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	shader := shaderImpl.(*shader11)
	if shader.is3D {
		return errors.New("directx: DrawQuads does not support 3D shaders")
	}
	if quadOffset < 0 {
		return fmt.Errorf("directx: negative quad offset %d", quadOffset)
	}
	hasQuads := false
	for _, r := range dstRegions {
		if r.QuadCount > 0 {
			hasQuads = true
			break
		}
	}
	if !hasQuads {
		return nil
	}
	if g.quadInstanceBuffer == nil {
		return errors.New("directx: DrawQuads called without quad instance buffer")
	}
	vs, err := g.quadVertexStage(shader.textureCount)
	if err != nil {
		return err
	}

	dst := dstImage.(*image11)
	if err := g.prepareDraw(dst, srcImages, shader, vs, g.quadInstanceBuffer, graphics.QuadInstanceBytes, nil, blend, graphicsdriver.RenderState{}, uniforms, versions); err != nil {
		return err
	}

	st := &g.state
	ctx := g.deviceContext
	for _, dstRegion := range dstRegions {
		if dstRegion.QuadCount <= 0 {
			continue
		}
		r := _D3D11_RECT{
			left:   int32(dstRegion.Region.Min.X),
			top:    int32(dstRegion.Region.Min.Y),
			right:  int32(dstRegion.Region.Max.X),
			bottom: int32(dstRegion.Region.Max.Y),
		}
		if !st.scissorValid || st.scissor != r {
			ctx.RSSetScissorRects([]_D3D11_RECT{r})
			st.scissor = r
			st.scissorValid = true
		}
		ctx.DrawInstanced(6, uint32(dstRegion.QuadCount), 0, uint32(quadOffset))
		quadOffset += dstRegion.QuadCount
	}

	return nil
}

func (g *graphics11) blendState(blend graphicsdriver.Blend) (*_ID3D11BlendState, error) {
	writeMask := uint8(_D3D11_COLOR_WRITE_ENABLE_ALL)
	key := blendStateKey{
		blend:     blend,
		writeMask: writeMask,
	}
	if bs, ok := g.blendStates[key]; ok {
		return bs, nil
	}

	bs, err := g.device.CreateBlendState(&_D3D11_BLEND_DESC{
		AlphaToCoverageEnable:  0,
		IndependentBlendEnable: 0,
		RenderTarget: [8]_D3D11_RENDER_TARGET_BLEND_DESC{
			{
				BlendEnable:           1,
				SrcBlend:              blendFactorToD3D[_D3D11_BLEND](blend.BlendFactorSourceRGB, false),
				DestBlend:             blendFactorToD3D[_D3D11_BLEND](blend.BlendFactorDestinationRGB, false),
				BlendOp:               blendOperationToD3D[_D3D11_BLEND_OP](blend.BlendOperationRGB),
				SrcBlendAlpha:         blendFactorToD3D[_D3D11_BLEND](blend.BlendFactorSourceAlpha, true),
				DestBlendAlpha:        blendFactorToD3D[_D3D11_BLEND](blend.BlendFactorDestinationAlpha, true),
				BlendOpAlpha:          blendOperationToD3D[_D3D11_BLEND_OP](blend.BlendOperationAlpha),
				RenderTargetWriteMask: writeMask,
			},
		},
	})
	if err != nil {
		return nil, err
	}

	if g.blendStates == nil {
		g.blendStates = map[blendStateKey]*_ID3D11BlendState{}
	}
	g.blendStates[key] = bs
	return bs, nil
}

func cullModeToD3D11(c graphicsdriver.CullMode) _D3D11_CULL_MODE {
	switch c {
	case graphicsdriver.CullNone:
		return _D3D11_CULL_NONE
	case graphicsdriver.CullBack:
		return _D3D11_CULL_BACK
	case graphicsdriver.CullFront:
		return _D3D11_CULL_FRONT
	default:
		panic(fmt.Sprintf("directx: invalid cull mode %d", c))
	}
}

func depthFuncToD3D11(f graphicsdriver.DepthFunc) _D3D11_COMPARISON_FUNC {
	switch f {
	case graphicsdriver.DepthNone, graphicsdriver.DepthAlways:
		return _D3D11_COMPARISON_ALWAYS
	case graphicsdriver.DepthLess:
		return _D3D11_COMPARISON_LESS
	case graphicsdriver.DepthLessEqual:
		return _D3D11_COMPARISON_LESS_EQUAL
	case graphicsdriver.DepthGreater:
		return _D3D11_COMPARISON_GREATER
	case graphicsdriver.DepthGreaterEqual:
		return _D3D11_COMPARISON_GREATER_EQUAL
	case graphicsdriver.DepthEqual:
		return _D3D11_COMPARISON_EQUAL
	default:
		panic(fmt.Sprintf("directx: invalid depth func %d", f))
	}
}

func (g *graphics11) rasterizerStateFor(key rasterizerStateKey11) (*_ID3D11RasterizerState, error) {
	if key == (rasterizerStateKey11{}) && g.rasterizerState != nil {
		return g.rasterizerState, nil
	}
	if rs, ok := g.rasterizerStates[key]; ok {
		return rs, nil
	}
	var depthClip _BOOL
	if key.depthClip {
		depthClip = 1
	}
	var frontCCW _BOOL
	if key.frontCCW {
		frontCCW = 1
	}
	rs, err := g.device.CreateRasterizerState(&_D3D11_RASTERIZER_DESC{
		FillMode:              _D3D11_FILL_SOLID,
		CullMode:              cullModeToD3D11(key.cullMode),
		FrontCounterClockwise: frontCCW,
		DepthClipEnable:       depthClip,
		ScissorEnable:         1,
	})
	if err != nil {
		return nil, err
	}
	if g.rasterizerStates == nil {
		g.rasterizerStates = map[rasterizerStateKey11]*_ID3D11RasterizerState{}
	}
	g.rasterizerStates[key] = rs
	return rs, nil
}

func (g *graphics11) depthStencilStateFor(key depthStencilStateKey11) (*_ID3D11DepthStencilState, error) {
	if dss, ok := g.depthStencilStates[key]; ok {
		return dss, nil
	}
	var depthEnable _BOOL
	if key.depthTest != graphicsdriver.DepthNone || key.depthWrite {
		depthEnable = 1
	}
	writeMask := _D3D11_DEPTH_WRITE_MASK_ZERO
	if key.depthWrite {
		writeMask = _D3D11_DEPTH_WRITE_MASK_ALL
	}
	dss, err := g.device.CreateDepthStencilState(&_D3D11_DEPTH_STENCIL_DESC{
		DepthEnable:    depthEnable,
		DepthWriteMask: writeMask,
		DepthFunc:      depthFuncToD3D11(key.depthTest),
	})
	if err != nil {
		return nil, err
	}
	if g.depthStencilStates == nil {
		g.depthStencilStates = map[depthStencilStateKey11]*_ID3D11DepthStencilState{}
	}
	g.depthStencilStates[key] = dss
	return dss, nil
}

const clearDepthHLSL11 = `cbuffer ClearDepthCB : register(b0) { float depth; float3 pad; };
float4 main(uint vid : SV_VertexID) : SV_Position {
	float2 pos = float2((vid == 1u) ? 3.0 : -1.0, (vid == 2u) ? 3.0 : -1.0);
	return float4(pos, depth, 1.0);
}
`

func (g *graphics11) ensureClearDepthResources() error {
	if g.clearDepthVS == nil {
		blob, err := _D3DCompile([]byte(clearDepthHLSL11), "clear_depth", nil, nil, "main", VertexShaderProfile, shaderCompileFlags, 0)
		if err != nil {
			return fmt.Errorf("directx: D3DCompile for depth clear vertex shader failed: %w", err)
		}
		defer blob.Release()
		vs, err := g.device.CreateVertexShader(blob.GetBufferPointer(), blob.GetBufferSize(), nil)
		if err != nil {
			return err
		}
		g.clearDepthVS = vs
	}
	if g.clearDepthCB == nil {
		cb, err := g.newConstantBuffer(16)
		if err != nil {
			return err
		}
		g.clearDepthCB = cb
	}
	return nil
}

func (g *graphics11) clearDepthRegion(dst *image11, depth float32, region image.Rectangle) error {
	if err := g.ensureClearDepthResources(); err != nil {
		return err
	}
	rs, err := g.rasterizerStateFor(rasterizerStateKey11{cullMode: graphicsdriver.CullNone, depthClip: true})
	if err != nil {
		return err
	}
	dss, err := g.depthStencilStateFor(depthStencilStateKey11{depthTest: graphicsdriver.DepthAlways, depthWrite: true})
	if err != nil {
		return err
	}

	ctx := g.deviceContext
	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := ctx.Map(unsafe.Pointer(g.clearDepthCB), 0, _D3D11_MAP_WRITE_DISCARD, 0, &mapped); err != nil {
		return err
	}
	copy(unsafe.Slice((*float32)(mapped.pData), 4), []float32{depth, 0, 0, 0})
	ctx.Unmap(unsafe.Pointer(g.clearDepthCB), 0)

	w, h := dst.internalSize()
	ctx.OMSetRenderTargets(nil, dst.depthStencilView)
	ctx.RSSetViewports([]_D3D11_VIEWPORT{
		{
			TopLeftX: 0,
			TopLeftY: 0,
			Width:    float32(w),
			Height:   float32(h),
			MinDepth: 0,
			MaxDepth: 1,
		},
	})
	ctx.RSSetScissorRects([]_D3D11_RECT{
		{
			left:   int32(region.Min.X),
			top:    int32(region.Min.Y),
			right:  int32(region.Max.X),
			bottom: int32(region.Max.Y),
		},
	})
	ctx.IASetInputLayout(nil)
	ctx.VSSetShader(g.clearDepthVS, nil)
	ctx.PSSetShader(nil, nil)
	ctx.VSSetConstantBuffers(0, []*_ID3D11Buffer{g.clearDepthCB})
	ctx.RSSetState(rs)
	ctx.OMSetDepthStencilState(dss, 0)
	ctx.Draw(3, 0)

	// Pipeline state was modified behind DrawTriangles; reset cached bindings.
	g.state = drawState11{}
	return nil
}
