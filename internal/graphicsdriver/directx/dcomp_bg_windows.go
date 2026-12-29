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
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// dcompSolidPainter makes the contents of the opaque background behind an underlay visual (see
// compositionHost.SetUnderlayVisualBackground). The host's threads call it, never with the lock of a
// DirectComposition tree held, as painting takes as long as the GPU does.
type dcompSolidPainter interface {
	// createPaintedSwapChain returns a new 1x1 composition swap chain that no visual shows yet, filled
	// with the opaque color (r, g, b) and presented, once the GPU has finished it. The caller owns the
	// swap chain, and any thread may release it at any time. occluded reports that the present did not
	// show the color, so that the caller must paint again later.
	createPaintedSwapChain(r, g, b uint8) (sc *_IDXGISwapChain, occluded bool, err error)

	// isClosed reports whether close was called. It does not wait for a painting in progress.
	isClosed() bool

	// close makes the painter refuse to paint from now on, and returns after the painting in progress,
	// if any. The swap chains painted before stay valid.
	close()
}

// errDCompPainterClosed is returned for a background asked for after the driver was closed.
var errDCompPainterClosed = errors.New("directx: the graphics is closed")

// dcompPaintWaitLimit is how long createPaintedSwapChain waits for the GPU to finish a 1x1 clear before
// it gives up on the helper device. Tests change it.
var dcompPaintWaitLimit = 5 * time.Second

// dcompSolidPainter11 is the dcompSolidPainter of both the Direct3D 11 and the Direct3D 12 driver. It
// paints with a Direct3D 11 device of its own: a DirectComposition tree shows the composition swap
// chains of any device, and a second Direct3D 12 queue would need its own fence and its own rules for
// work that might still run.
//
// It knows nothing of the driver but driverType, so that the host's threads never read what the
// rendering thread's Close clears. mu is a leaf lock: nothing else is locked while it is held, neither
// a DirectComposition tree nor anything of the rendering thread.
type dcompSolidPainter11 struct {
	// driverType is the kind of the driver's own device, set once before the painter is shared.
	driverType _D3D_DRIVER_TYPE

	// closed is set by close, with mu held. isClosed reads it without mu, which a painting holds for
	// as long as it takes.
	closed atomic.Bool

	// mu guards the helper objects below and serializes the calls into context, as the device's
	// immediate context is not safe for concurrent use. The objects are created by the first painting
	// and again after the helper device is lost.
	mu      sync.Mutex
	device  *_ID3D11Device
	context *_ID3D11DeviceContext
	factory *_IDXGIFactory4
	query   *_ID3D11Query
}

var _ dcompSolidPainter = (*dcompSolidPainter11)(nil)

// newDCompSolidPainter11 returns a painter for a driver whose device is of driverType. It creates
// nothing until the first painting.
func newDCompSolidPainter11(driverType _D3D_DRIVER_TYPE) *dcompSolidPainter11 {
	return &dcompSolidPainter11{driverType: driverType}
}

func (p *dcompSolidPainter11) isClosed() bool {
	return p.closed.Load()
}

func (p *dcompSolidPainter11) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed.Store(true)
	p.releaseLocked()
}

// initLocked creates the helper device, its factory and the query to wait for the GPU with, unless
// they exist.
func (p *dcompSolidPainter11) initLocked() (ferr error) {
	if p.device != nil {
		return nil
	}
	defer func() {
		if ferr != nil {
			p.releaseLocked()
		}
	}()

	// A process of the Direct3D 12 driver has not necessarily loaded d3d11.dll.
	if err := procD3D11CreateDevice.Find(); err != nil {
		return err
	}
	// The adapter must be nil for a driver type other than unknown. Any feature level can clear a
	// render target, so the default ones are asked for. Without
	// D3D11_CREATE_DEVICE_SINGLETHREADED, the swap chains may be released on any thread.
	d, _, ctx, err := _D3D11CreateDevice(nil, p.driverType, 0, uint32(_D3D11_CREATE_DEVICE_BGRA_SUPPORT), nil, true, true)
	if err != nil {
		return err
	}
	p.device = (*_ID3D11Device)(d)
	p.context = (*_ID3D11DeviceContext)(ctx)
	if p.device == nil || p.context == nil {
		return errors.New("directx: D3D11CreateDevice returned no device")
	}

	dd, err := p.device.QueryInterface(&_IID_IDXGIDevice)
	if err != nil {
		return err
	}
	dxgiDevice := (*_IDXGIDevice)(dd)
	defer dxgiDevice.Release()

	adapter, err := dxgiDevice.GetAdapter()
	if err != nil {
		return err
	}
	defer adapter.Release()

	f, err := adapter.GetParent(&_IID_IDXGIFactory4)
	if err != nil {
		return err
	}
	if f == nil {
		return errors.New("directx: IDXGIFactory4 is not available")
	}
	p.factory = (*_IDXGIFactory4)(f)

	q, err := p.device.CreateQuery(&_D3D11_QUERY_DESC{Query: _D3D11_QUERY_EVENT})
	if err != nil {
		return err
	}
	p.query = q
	return nil
}

// releaseLocked releases the helper objects. The swap chains painted with them keep the device alive
// for as long as they need it.
func (p *dcompSolidPainter11) releaseLocked() {
	if p.query != nil {
		p.query.Release()
		p.query = nil
	}
	if p.factory != nil {
		p.factory.Release()
		p.factory = nil
	}
	if p.context != nil {
		p.context.Release()
		p.context = nil
	}
	if p.device != nil {
		p.device.Release()
		p.device = nil
	}
}

func (p *dcompSolidPainter11) createPaintedSwapChain(r, g, b uint8) (_ *_IDXGISwapChain, _ bool, ferr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return nil, false, errDCompPainterClosed
	}
	sc, occluded, err := p.paintLocked(r, g, b)
	if err != nil {
		// The helper device is not the driver's: its loss must not pass for the loss of that one, so the
		// error is not wrapped.
		return nil, false, fmt.Errorf("directx: painting an underlay background failed: %v", err)
	}
	return sc, occluded, nil
}

func (p *dcompSolidPainter11) paintLocked(r, g, b uint8) (_ *_IDXGISwapChain, _ bool, ferr error) {
	if err := p.initLocked(); err != nil {
		return nil, false, err
	}
	// Registered first, to run last: the swap chain is released before its device is.
	discard := false
	defer func() {
		if ferr == nil {
			return
		}
		// A lost helper device is discarded, for the next painting to create another one. So is one
		// that did not finish in time: Direct3D 11 keeps what the GPU still uses alive by itself.
		if discard || p.device.GetDeviceRemovedReason() != nil {
			p.releaseLocked()
		}
	}()

	// The swap chain is new for each painting and never presented again: what a visual shows changes
	// only with a commit of its tree, not with a present. The first back buffer of a new swap chain is
	// buffer 0.
	sc, err := p.factory.CreateSwapChainForComposition(unsafe.Pointer(p.device), &_DXGI_SWAP_CHAIN_DESC1{
		Width:       1,
		Height:      1,
		Format:      _DXGI_FORMAT_B8G8R8A8_UNORM,
		SampleDesc:  _DXGI_SAMPLE_DESC{Count: 1, Quality: 0},
		BufferUsage: _DXGI_USAGE_RENDER_TARGET_OUTPUT,
		BufferCount: 2,
		Scaling:     _DXGI_SCALING_STRETCH,
		SwapEffect:  _DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL,
		AlphaMode:   _DXGI_ALPHA_MODE_IGNORE,
		Flags:       0,
	}, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if ferr != nil {
			sc.Release()
		}
	}()

	buf, err := sc.GetBuffer(0, &_IID_ID3D11Texture2D)
	if err != nil {
		return nil, false, err
	}
	tex := (*_ID3D11Texture2D)(buf)
	rtv, err := p.device.CreateRenderTargetView(unsafe.Pointer(tex), nil)
	if err != nil {
		tex.Release()
		return nil, false, err
	}
	p.context.ClearRenderTargetView(rtv, &[4]float32{float32(r) / 255, float32(g) / 255, float32(b) / 255, 1})
	rtv.Release()
	tex.Release()

	occluded, err := sc.Present(0, 0)
	if err != nil {
		return nil, false, err
	}
	// The compositor might show the swap chain as soon as a commit attaches it, so the GPU must have
	// finished the clear by then.
	if err := p.waitLocked(); err != nil {
		discard = errors.Is(err, errDCompPaintTimeout)
		return nil, false, err
	}
	return sc, occluded, nil
}

var errDCompPaintTimeout = errors.New("directx: the GPU did not finish in time")

// waitLocked waits until the GPU has finished what the helper context has submitted so far.
func (p *dcompSolidPainter11) waitLocked() error {
	p.context.End(unsafe.Pointer(p.query))
	p.context.Flush()

	start := time.Now()
	var done uint32
	for spin := 0; ; spin++ {
		ready, err := p.context.GetData(unsafe.Pointer(p.query), unsafe.Pointer(&done), uint32(unsafe.Sizeof(done)), 0)
		if err != nil {
			return err
		}
		if ready {
			if done != 0 {
				return nil
			}
			if reason := p.device.GetDeviceRemovedReason(); reason != nil {
				return reason
			}
			return errors.New("directx: ID3D11DeviceContext::GetData returned FALSE for event query")
		}
		if spin < 8 {
			runtime.Gosched()
			continue
		}
		if reason := p.device.GetDeviceRemovedReason(); reason != nil {
			return reason
		}
		if time.Since(start) >= dcompPaintWaitLimit {
			return errDCompPaintTimeout
		}
		time.Sleep(time.Millisecond)
	}
}
