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

package d3d11

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"structs"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxUpdateStride is the largest row length of a texture update, in bytes.
	maxUpdateStride = 1 << 24
	// maxReadBytes is the largest output of a texture read, in bytes. It is the largest transfer
	// of the design.
	maxReadBytes = 64 << 20
	// maxPendingBytes is the number of bytes of closed resources and of updates at which the device waits for
	// the GPU.
	maxPendingBytes = 64 << 20
	// minClosedBytes is the smallest number of bytes that a closed buffer or texture counts, so the device
	// waits after 1024 small ones.
	minClosedBytes = 64 << 10
	// tileSide is the approximate side of a GPU tile, in texels. A GPU stores a texture in tiles, so a texture
	// or an update of 1 by 8192 texels takes much more memory than its texels.
	tileSide = 128
)

var (
	_ gpu3d.Buffer  = (*buffer3D)(nil)
	_ gpu3d.Texture = (*texture3D)(nil)
)

// buffer3D is a Direct3D 11 buffer. It implements gpu3d.Buffer.
type buffer3D struct {
	dev  *Device3D
	desc gpu3d.BufferDesc
	buf  *_ID3D11Buffer
}

// texture3D is a Direct3D 11 2D texture with one mip level. It implements gpu3d.Texture.
type texture3D struct {
	dev  *Device3D
	desc gpu3d.TextureDesc
	tex  *_ID3D11Texture2D
	rtv  *_ID3D11RenderTargetView   // nil unless the texture is a render target
	srv  *_ID3D11ShaderResourceView // nil unless the texture is sampled
	dsv  *_ID3D11DepthStencilView   // nil unless the texture has UsageDepthStencil
}

// ready returns an error when the device is closed or removed.
func (d *Device3D) ready() error {
	if d.context == nil {
		return errors.New("d3d11: device is closed")
	}
	return d.Lost()
}

// Lost returns nil while the device works. After the GPU removed or reset the device, it returns the
// reason that ID3D11Device::GetDeviceRemovedReason gives. A closed device has no reason, so Lost returns
// nil after Close. Lost runs on the thread of the device, like every other method.
func (d *Device3D) Lost() error {
	if d.device == nil {
		return nil
	}
	if err := d.device.GetDeviceRemovedReason(); err != nil {
		return fmt.Errorf("d3d11: the device is removed: %w", err)
	}
	return nil
}

// countPending counts n bytes of a closed resource or of an update. Direct3D 11 keeps this memory until the
// GPU ran the commands before it, so the device waits for the GPU after maxPendingBytes bytes.
func (d *Device3D) countPending(n int) {
	d.pendingBytes += n
	if d.pendingBytes < maxPendingBytes {
		return
	}
	d.pendingBytes = 0
	d.finish()
}

// finish waits until the GPU ran all commands, and then it destroys the closed resources. The read of a texel
// needs the result, so it waits. A flush alone only starts the commands, so the memory still grows while the
// GPU is slower than the guest. Without the flush, some closed resources stay. When the texel gives an error,
// the flush alone runs. A closed device has nothing to finish.
func (d *Device3D) finish() {
	if d.context == nil {
		return
	}
	t, err := d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	if err == nil {
		_, _ = t.Read(image.Rect(0, 0, 1, 1), gpu3d.FormatRGBA8.Size())
		t.Close()
	}
	d.context.Flush()
}

// ready returns an error when the buffer or its device is closed.
func (b *buffer3D) ready() error {
	if b.buf == nil {
		return errors.New("d3d11: buffer is closed")
	}
	return b.dev.ready()
}

// ready returns an error when the texture or its device is closed.
func (t *texture3D) ready() error {
	if t.tex == nil {
		return errors.New("d3d11: texture is closed")
	}
	return t.dev.ready()
}

// bounds returns the rectangle of all texels of the texture.
func (t *texture3D) bounds() image.Rectangle {
	return image.Rect(0, 0, t.desc.Width, t.desc.Height)
}

// NewBuffer creates a buffer of zeros. The buffer has no constant usage.
func (d *Device3D) NewBuffer(desc gpu3d.BufferDesc) (gpu3d.Buffer, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if desc.Usage&gpu3d.UsageConstant != 0 {
		return nil, errors.New("d3d11: buffer with UsageConstant is not supported")
	}
	if err := d.ready(); err != nil {
		return nil, err
	}

	var bind uint32
	if desc.Usage&gpu3d.UsageVertex != 0 {
		bind |= uint32(_D3D11_BIND_VERTEX_BUFFER)
	}
	if desc.Usage&gpu3d.UsageIndex != 0 {
		bind |= uint32(_D3D11_BIND_INDEX_BUFFER)
	}

	// The initial data is zero, so the new buffer never shows older GPU memory.
	zero := make([]byte, desc.Size)
	buf, err := d.device.CreateBuffer(&_D3D11_BUFFER_DESC{
		ByteWidth: uint32(desc.Size),
		Usage:     _D3D11_USAGE_DEFAULT,
		BindFlags: bind,
	}, &_D3D11_SUBRESOURCE_DATA{pSysMem: unsafe.Pointer(&zero[0])})
	runtime.KeepAlive(zero)
	if err != nil {
		return nil, err
	}
	return &buffer3D{dev: d, desc: desc, buf: buf}, nil
}

// Update copies p to the buffer at byte offset off. The range must lie inside the buffer.
func (b *buffer3D) Update(off int, p []byte) error {
	if err := b.ready(); err != nil {
		return err
	}
	if off < 0 {
		return fmt.Errorf("d3d11: buffer offset %d is negative", off)
	}
	// Subtracting the offset cannot overflow, because the offset is not negative.
	if len(p) > b.desc.Size-off {
		return fmt.Errorf("d3d11: %d bytes at offset %d are outside the %d byte buffer", len(p), off, b.desc.Size)
	}
	if len(p) == 0 {
		return nil
	}

	box := _D3D11_BOX{
		left:   uint32(off),
		top:    0,
		front:  0,
		right:  uint32(off + len(p)),
		bottom: 1,
		back:   1,
	}
	b.dev.context.UpdateSubresource(unsafe.Pointer(b.buf), 0, &box, unsafe.Pointer(&p[0]), 0, 0)
	b.dev.countPending(len(p))
	return nil
}

// Close releases the buffer. A second call does nothing.
func (b *buffer3D) Close() {
	if b.buf != nil {
		b.buf.Release()
		b.buf = nil
		b.dev.countPending(max(b.desc.Size, minClosedBytes))
	}
}

// _D3D11_TEX2D_SRV_DESC is _D3D11_SHADER_RESOURCE_VIEW_DESC with the union member Texture2D. The
// union of _D3D11_SHADER_RESOURCE_VIEW_DESC has no field names, so a view of a format that differs
// from the texture format uses this layout.
type _D3D11_TEX2D_SRV_DESC struct {
	_               structs.HostLayout
	Format          _DXGI_FORMAT
	ViewDimension   _D3D11_SRV_DIMENSION
	MostDetailedMip uint32
	MipLevels       uint32
	_               [2]uint32
}

// The two layouts have the same size, so a pointer to one can pass as a pointer to the other.
var _ [unsafe.Sizeof(_D3D11_TEX2D_SRV_DESC{}) - unsafe.Sizeof(_D3D11_SHADER_RESOURCE_VIEW_DESC{})]byte
var _ [unsafe.Sizeof(_D3D11_SHADER_RESOURCE_VIEW_DESC{}) - unsafe.Sizeof(_D3D11_TEX2D_SRV_DESC{})]byte

// dxgiTextureFormat returns the DXGI format of the texture of a format. A depth format has a typeless
// texture, and its views have the formats of depthViewFormats. It returns false for a format that is
// not a color format or a depth format.
func dxgiTextureFormat(f gpu3d.Format) (_DXGI_FORMAT, bool) {
	switch f {
	case gpu3d.FormatD24S8:
		return _DXGI_FORMAT_R24G8_TYPELESS, true
	case gpu3d.FormatRGBA8, gpu3d.FormatRGBX8:
		return _DXGI_FORMAT_R8G8B8A8_UNORM, true
	case gpu3d.FormatBGRA8, gpu3d.FormatBGRX8:
		return _DXGI_FORMAT_B8G8R8A8_UNORM, true
	case gpu3d.FormatR8:
		return _DXGI_FORMAT_R8_UNORM, true
	case gpu3d.FormatRGBA16F:
		return _DXGI_FORMAT_R16G16B16A16_FLOAT, true
	}
	return _DXGI_FORMAT_UNKNOWN, false
}

// The typeless DXGI formats of a FormatD24S8 texture and of its shader view.
const (
	_DXGI_FORMAT_R24G8_TYPELESS        _DXGI_FORMAT = 44
	_DXGI_FORMAT_R24_UNORM_X8_TYPELESS _DXGI_FORMAT = 46
)

// The views of a FormatD24S8 texture. The depth view reads and writes the depth and the stencil, and
// the shader view reads the depth as (D, 0, 0, 1).
const (
	depthViewFormat = _DXGI_FORMAT_D24_UNORM_S8_UINT
	depthReadFormat = _DXGI_FORMAT_R24_UNORM_X8_TYPELESS
)

// newDepthClear is the first clear of a depth target. A new depth target holds the depth 0 and the
// stencil 0.
var newDepthClear = gpu3d.DepthStencilClear{Depth: true, Stencil: true}

// unusedAlpha reports whether the alpha byte of f is not used.
func unusedAlpha(f gpu3d.Format) bool {
	return f == gpu3d.FormatRGBX8 || f == gpu3d.FormatBGRX8
}

// rectBox returns the Direct3D box of the rectangle r of a 2D texture.
func rectBox(r image.Rectangle) _D3D11_BOX {
	return _D3D11_BOX{
		left:   uint32(r.Min.X),
		top:    uint32(r.Min.Y),
		front:  0,
		right:  uint32(r.Max.X),
		bottom: uint32(r.Max.Y),
		back:   1,
	}
}

// NewTexture creates a 2D texture of zeros with one mip level and one array element.
func (d *Device3D) NewTexture(desc gpu3d.TextureDesc) (gpu3d.Texture, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	format, ok := dxgiTextureFormat(desc.Format)
	if !ok {
		return nil, fmt.Errorf("d3d11: texture format %d has no DXGI format", desc.Format)
	}

	var bind uint32
	isTarget := desc.Usage&gpu3d.UsageRenderTarget != 0
	isDepth := desc.Usage&gpu3d.UsageDepthStencil != 0
	if isTarget {
		bind |= uint32(_D3D11_BIND_RENDER_TARGET)
	}
	if isDepth {
		bind |= uint32(_D3D11_BIND_DEPTH_STENCIL)
	}
	if desc.Usage&gpu3d.UsageSampled != 0 {
		bind |= uint32(_D3D11_BIND_SHADER_RESOURCE)
	}

	// A render target and a depth target are cleared through their views. Any other texture gets
	// zeros as initial data.
	var initial *_D3D11_SUBRESOURCE_DATA
	var zero []byte
	if !isTarget && !isDepth {
		zero = make([]byte, desc.Width*desc.Height*desc.Format.Size())
		initial = &_D3D11_SUBRESOURCE_DATA{
			pSysMem:     unsafe.Pointer(&zero[0]),
			SysMemPitch: uint32(desc.Width * desc.Format.Size()),
		}
	}
	tex, err := d.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:      uint32(desc.Width),
		Height:     uint32(desc.Height),
		MipLevels:  1,
		ArraySize:  1,
		Format:     format,
		SampleDesc: _DXGI_SAMPLE_DESC{Count: 1},
		Usage:      _D3D11_USAGE_DEFAULT,
		BindFlags:  bind,
	}, initial)
	runtime.KeepAlive(zero)
	if err != nil {
		return nil, err
	}

	t := &texture3D{dev: d, desc: desc, tex: tex}
	if isTarget {
		rtv, err := d.device.CreateRenderTargetView(unsafe.Pointer(tex), nil)
		if err != nil {
			t.Close()
			return nil, err
		}
		t.rtv = rtv
		d.context.ClearRenderTargetView(rtv, &[4]float32{})
	}
	if isDepth {
		dsv, err := d.device.CreateDepthStencilView(unsafe.Pointer(tex), &_D3D11_DEPTH_STENCIL_VIEW_DESC{
			Format:        depthViewFormat,
			ViewDimension: _D3D11_DSV_DIMENSION_TEXTURE2D,
		})
		if err != nil {
			t.Close()
			return nil, err
		}
		t.dsv = dsv
		if err := d.clearDepthStencil(t, newDepthClear); err != nil {
			t.Close()
			return nil, err
		}
	}
	if desc.Usage&gpu3d.UsageSampled != 0 {
		srv, err := d.newShaderView(tex, desc.Format)
		if err != nil {
			t.Close()
			return nil, err
		}
		t.srv = srv
	}
	return t, nil
}

// newShaderView returns the shader resource view of a texture of the format f. A view of a color
// format has no description, so it covers the one level with the format of the texture. A view of a
// depth format reads the depth bits.
func (d *Device3D) newShaderView(tex *_ID3D11Texture2D, f gpu3d.Format) (*_ID3D11ShaderResourceView, error) {
	if !f.Depth() {
		return d.device.CreateShaderResourceView(unsafe.Pointer(tex), nil)
	}
	desc := _D3D11_TEX2D_SRV_DESC{
		Format:        depthReadFormat,
		ViewDimension: _D3D11_SRV_DIMENSION_TEXTURE2D,
		MipLevels:     1,
	}
	return d.device.CreateShaderResourceView(unsafe.Pointer(tex), (*_D3D11_SHADER_RESOURCE_VIEW_DESC)(unsafe.Pointer(&desc)))
}

// Update copies the rectangle r of p to the texture. The rows of p are stride bytes apart. An
// empty rectangle changes nothing.
func (t *texture3D) Update(r image.Rectangle, p []byte, stride int) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Format.Depth() {
		return errors.New("d3d11: Update of a depth texture is not supported")
	}
	if r.Empty() {
		return nil
	}
	if !r.In(t.bounds()) {
		return fmt.Errorf("d3d11: update rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row || stride > maxUpdateStride {
		return fmt.Errorf("d3d11: update stride %d is outside %d to %d", stride, row, maxUpdateStride)
	}
	// The int64 values hold the largest stride times the largest row count.
	need := int64(stride)*int64(h-1) + int64(row)
	if int64(len(p)) < need {
		return fmt.Errorf("d3d11: update data has %d bytes, needs %d", len(p), need)
	}

	box := rectBox(r)
	t.dev.context.UpdateSubresource(unsafe.Pointer(t.tex), 0, &box, unsafe.Pointer(&p[0]), uint32(stride), 0)
	t.dev.countPending(tiledBytes(w, h, t.desc.Format))
	return nil
}

// Clear sets every texel to the color c. The texture needs UsageRenderTarget.
func (t *texture3D) Clear(c [4]float32) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.rtv == nil {
		return errors.New("d3d11: Clear needs a texture with UsageRenderTarget")
	}
	t.dev.context.ClearRenderTargetView(t.rtv, &c)
	return nil
}

// ClearDepthStencil sets the parts of every texel that c selects. The texture needs UsageDepthStencil.
func (t *texture3D) ClearDepthStencil(c gpu3d.DepthStencilClear) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := t.ready(); err != nil {
		return err
	}
	if t.dsv == nil {
		return errors.New("d3d11: ClearDepthStencil needs a texture with UsageDepthStencil")
	}
	return t.dev.clearDepthStencil(t, c)
}

// Read returns the rectangle r of the texture with rows of stride bytes. The padding is 0. For
// a format without alpha, the alpha byte is 255.
func (t *texture3D) Read(r image.Rectangle, stride int) ([]byte, error) {
	if err := t.ready(); err != nil {
		return nil, err
	}
	if t.desc.Format.Depth() {
		return nil, errors.New("d3d11: Read of a depth texture is not supported")
	}
	if r.Empty() {
		return []byte{}, nil
	}
	if !r.In(t.bounds()) {
		return nil, fmt.Errorf("d3d11: read rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row {
		return nil, fmt.Errorf("d3d11: read stride %d is less than %d", stride, row)
	}
	// The division cannot overflow, and it keeps stride*h at or below the limit.
	if stride > maxReadBytes/h {
		return nil, fmt.Errorf("d3d11: read of %d rows with stride %d is above %d bytes", h, stride, maxReadBytes)
	}
	format, _ := dxgiTextureFormat(t.desc.Format)

	staging, err := t.dev.device.CreateTexture2D(&_D3D11_TEXTURE2D_DESC{
		Width:          uint32(w),
		Height:         uint32(h),
		MipLevels:      1,
		ArraySize:      1,
		Format:         format,
		SampleDesc:     _DXGI_SAMPLE_DESC{Count: 1},
		Usage:          _D3D11_USAGE_STAGING,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
	}, nil)
	if err != nil {
		return nil, err
	}
	defer staging.Release()

	box := rectBox(r)
	t.dev.context.CopySubresourceRegion(unsafe.Pointer(staging), 0, 0, 0, 0, unsafe.Pointer(t.tex), 0, &box)

	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := t.dev.context.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		return nil, err
	}
	defer t.dev.context.Unmap(unsafe.Pointer(staging), 0)

	rowPitch := int(mapped.RowPitch)
	// The last row ends with its texels, so the mapped slice needs no padding after it.
	src := unsafe.Slice((*byte)(mapped.pData), rowPitch*(h-1)+row)
	out := make([]byte, stride*h)
	for y := 0; y < h; y++ {
		copy(out[y*stride:y*stride+row], src[y*rowPitch:y*rowPitch+row])
	}
	if unusedAlpha(t.desc.Format) {
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				out[y*stride+4*x+3] = 255
			}
		}
	}
	return out, nil
}

// Close releases the views and the texture. A second call does nothing.
func (t *texture3D) Close() {
	if t.srv != nil {
		t.srv.Release()
		t.srv = nil
	}
	if t.rtv != nil {
		t.rtv.Release()
		t.rtv = nil
	}
	if t.dsv != nil {
		t.dsv.Release()
		t.dsv = nil
	}
	if t.tex != nil {
		t.tex.Release()
		t.tex = nil
		t.dev.countPending(max(tiledBytes(t.desc.Width, t.desc.Height, t.desc.Format), minClosedBytes))
	}
}

// tiledBytes returns the bytes of w by h texels of the format f, with both sides rounded up to tileSide.
func tiledBytes(w, h int, f gpu3d.Format) int {
	up := func(side int) int { return (side + tileSide - 1) / tileSide * tileSide }
	return up(w) * up(h) * f.Size()
}
