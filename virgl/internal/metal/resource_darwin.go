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

package metal

import (
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxUpdateStride is the largest row length of a texture update, in bytes.
	maxUpdateStride = 1 << 24
	// maxReadBytes is the largest output of a texture read, in bytes. It is the largest transfer of the
	// design.
	maxReadBytes = 64 << 20
	// stagingAlign is the alignment of the rows of a staging buffer, in bytes. Each row starts at a
	// multiple of it, on Apple silicon and on Intel alike.
	stagingAlign = 256
	// maxStagingBytes is the largest staging buffer of a texture update or of a texture read. A larger
	// transfer goes in bands of rows, one staging buffer after the other. One row of the widest texture
	// has 64 KiB, so a band has at least one row.
	maxStagingBytes = 32 << 20
)

var (
	_ gpu3d.Buffer  = (*bufferMetal)(nil)
	_ gpu3d.Texture = (*textureMetal)(nil)
)

// bufferMetal is a Metal buffer of mtlStorageModeShared. It implements gpu3d.Buffer.
//
// The GPU reads a shared buffer when it runs a draw, not when the draw is encoded. So an update of a
// buffer that an encoded draw reads does not write that buffer: it writes a new buffer with the same
// bytes, and the next draws read the new one. The old buffer lives until the GPU ran its draws.
type bufferMetal struct {
	dev  *DeviceMetal
	desc gpu3d.BufferDesc
	buf  mtlBuffer // nil after Close
	// used is the number of the last command buffer with a draw that reads buf, or 0.
	used uint64
}

// pendingClear is the clear of a texture that no command buffer holds yet. The device encodes it with
// the next command that reads or writes the texture: as the load action of the render pass that draws
// into the texture, or as a render pass of its own. So a clear before the draws of a frame costs no pass.
//
// A new texture has the pending clear of every part to 0, which makes its first read give zeros.
type pendingClear struct {
	color   bool       // set every texel of a color texture to rgba
	rgba    [4]float32 // color of the clear
	depth   bool       // set the depth of every texel to z
	z       float32    // depth of the clear
	stencil bool       // set the stencil of every texel to s
	s       uint8      // stencil of the clear
}

// any reports whether a clear waits.
func (p pendingClear) any() bool {
	return p.color || p.depth || p.stencil
}

// textureMetal is a Metal 2D texture of mtlStorageModePrivate with one mip level. It implements
// gpu3d.Texture. Every texture is a render target of Metal, also one without gpu3d.UsageRenderTarget,
// because a render pass clears it.
type textureMetal struct {
	dev    *DeviceMetal
	desc   gpu3d.TextureDesc
	format mtlPixelFormat
	tex    mtlTexture // nil after Close
	// view is what a shader reads of a depth texture with gpu3d.UsageSampled: the depth as
	// (D, 0, 0, 1). It is nil for another texture, and a shader reads tex.
	view  mtlTexture
	clear pendingClear
	// used is the number of the last command buffer that reads or writes the texture, or 0.
	used uint64
}

// ready returns an error when the buffer or its device is closed, or when the device is lost.
func (b *bufferMetal) ready() error {
	if b.buf.id == 0 {
		return errors.New("metal: buffer is closed")
	}
	return b.dev.ready()
}

// ready returns an error when the texture or its device is closed, or when the device is lost.
func (t *textureMetal) ready() error {
	if t.tex.id == 0 {
		return errors.New("metal: texture is closed")
	}
	return t.dev.ready()
}

// bounds returns the rectangle of all texels of the texture.
func (t *textureMetal) bounds() image.Rectangle {
	return image.Rect(0, 0, t.desc.Width, t.desc.Height)
}

// sampled returns the texture that a shader reads.
func (t *textureMetal) sampled() mtlTexture {
	if t.view.id != 0 {
		return t.view
	}
	return t.tex
}

// newSharedBuffer returns a new buffer of n bytes of mtlStorageModeShared with its contents, which are
// zeros. The caller releases the buffer.
func (d *DeviceMetal) newSharedBuffer(n int) (mtlBuffer, []byte, error) {
	if d.allocShared != nil {
		return d.allocShared(n)
	}
	buf := d.dev.newBufferWithLength(uintptr(n), mtlResourceStorageModeShared)
	mem := buf.bytes()
	if mem == nil {
		buf.release()
		return mtlBuffer{}, nil, fmt.Errorf("metal: cannot create a buffer of %d bytes", n)
	}
	return buf, mem, nil
}

// NewBuffer creates a buffer of zeros. The buffer has no constant usage: the constants of a draw are
// bytes of the draw call.
func (d *DeviceMetal) NewBuffer(desc gpu3d.BufferDesc) (gpu3d.Buffer, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if desc.Usage&gpu3d.UsageConstant != 0 {
		return nil, errors.New("metal: buffer with UsageConstant is not supported")
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	b := &bufferMetal{dev: d, desc: desc}
	err := d.do(func() error {
		buf, mem, err := d.newSharedBuffer(desc.Size)
		if err != nil {
			return err
		}
		// Metal documents a new buffer as zeros. The clear makes the buffer independent of that, so it
		// never shows older memory of the GPU.
		clear(mem)
		b.buf = buf
		return nil
	})
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Update copies p to the buffer at byte offset off. The range must lie inside the buffer. A draw that
// is encoded before the update reads the bytes before the update.
func (b *bufferMetal) Update(off int, p []byte) error {
	if err := b.ready(); err != nil {
		return err
	}
	if off < 0 {
		return fmt.Errorf("metal: buffer offset %d is negative", off)
	}
	// Subtracting the offset cannot overflow, because the offset is not negative.
	if len(p) > b.desc.Size-off {
		return fmt.Errorf("metal: %d bytes at offset %d are outside the %d byte buffer", len(p), off, b.desc.Size)
	}
	if len(p) == 0 {
		return nil
	}
	d := b.dev
	return d.do(func() error {
		if !d.inUse(b.used) {
			copy(b.buf.bytes()[off:], p)
			return nil
		}
		// A draw that the GPU did not run yet reads the buffer. If replacing it would exceed the total
		// pending budget (for example, a single 256 MiB buffer), wait for the commands using it to finish
		// and update it in place instead of doubling peak GPU memory.
		cost := max(b.desc.Size, gpu3d.MinResourceBytes)
		if cost > maxPendingBytes || d.inflightBytes+d.pendingBytes+cost > maxTotalPendingBytes {
			if err := d.waitUntilDone(b.used); err != nil {
				return err
			}
			copy(b.buf.bytes()[off:], p)
			return nil
		}
		buf, mem, err := d.newSharedBuffer(b.desc.Size)
		if err != nil {
			return err
		}
		old := b.buf.bytes()
		copy(mem[:off], old[:off])
		copy(mem[off:], p)
		copy(mem[off+len(p):], old[off+len(p):])
		b.buf.release()
		b.buf, b.used = buf, 0
		d.pendingBytes += cost
		d.settle()
		return nil
	})
}

// Close releases the buffer. A draw that is encoded before reads the buffer all the same. A second
// call does nothing.
func (b *bufferMetal) Close() {
	if b.buf.id == 0 {
		return
	}
	d := b.dev
	withAutoreleasePool(func() {
		b.buf.release()
		b.buf = mtlBuffer{}
		if d.open && d.inUse(b.used) {
			d.pendingBytes += max(b.desc.Size, gpu3d.MinResourceBytes)
			d.settle()
		}
	})
}

// pixelFormatOf returns the Metal format of the texture of a format. The X formats share the format of
// their A formats, and FormatD24S8 is a depth of 32-bit float with a stencil of 8 bits, which every GPU
// of a Mac has. It returns false for a format that is not a color format or a depth format.
func pixelFormatOf(f gpu3d.Format) (mtlPixelFormat, bool) {
	switch f {
	case gpu3d.FormatRGBA8, gpu3d.FormatRGBX8:
		return mtlPixelFormatRGBA8Unorm, true
	case gpu3d.FormatBGRA8, gpu3d.FormatBGRX8:
		return mtlPixelFormatBGRA8Unorm, true
	case gpu3d.FormatR8:
		return mtlPixelFormatR8Unorm, true
	case gpu3d.FormatRGBA16F:
		return mtlPixelFormatRGBA16Float, true
	case gpu3d.FormatD24S8:
		return mtlPixelFormatDepth32Float_Stencil8, true
	}
	return mtlPixelFormatInvalid, false
}

// unusedAlpha reports whether the alpha byte of f is not used.
func unusedAlpha(f gpu3d.Format) bool {
	return f == gpu3d.FormatRGBX8 || f == gpu3d.FormatBGRX8
}

// depthSwizzle is the view of a depth texture that a shader reads: the depth in red, 0 in green and
// blue, and 1 in alpha. Metal alone gives (D, D, D, 1) on some GPUs.
var depthSwizzle = mtlTextureSwizzleChannels{
	red: mtlTextureSwizzleRed, green: mtlTextureSwizzleZero, blue: mtlTextureSwizzleZero, alpha: mtlTextureSwizzleOne,
}

// NewTexture creates a 2D texture of zeros with one mip level. The zeros are a pending clear, see
// pendingClear.
func (d *DeviceMetal) NewTexture(desc gpu3d.TextureDesc) (gpu3d.Texture, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	format, ok := pixelFormatOf(desc.Format)
	if !ok {
		return nil, fmt.Errorf("metal: texture format %d has no Metal format", desc.Format)
	}
	isDepth := desc.Format.Depth()
	usage := mtlTextureUsageRenderTarget | mtlTextureUsageShaderRead
	if isDepth {
		usage |= mtlTextureUsagePixelFormatView
	}
	t := &textureMetal{dev: d, desc: desc, format: format}
	if isDepth {
		t.clear = pendingClear{depth: true, stencil: true}
	} else {
		t.clear = pendingClear{color: true}
	}
	err := d.do(func() error {
		if t.tex = d.dev.newTexture(desc.Width, desc.Height, format, mtlStorageModePrivate, usage); t.tex.id == 0 {
			return fmt.Errorf("metal: cannot create a texture of %d by %d texels of format %d", desc.Width, desc.Height, desc.Format)
		}
		if isDepth && desc.Usage&gpu3d.UsageSampled != 0 {
			if t.view = t.tex.newTextureViewWithSwizzle(format, depthSwizzle); t.view.id == 0 {
				t.tex.release()
				t.tex = mtlTexture{}
				return errors.New("metal: cannot create the shader view of a depth texture")
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// colorAttachment returns the color attachment of a render pass that draws into t, with its clear
// color. It takes the pending clear: the pass clears the texture when one waits, and loads it otherwise.
func (t *textureMetal) colorAttachment() (mtlRenderPassAttachment, mtlClearColor) {
	a := mtlRenderPassAttachment{texture: t.tex, loadAction: mtlLoadActionLoad, storeAction: mtlStoreActionStore}
	var c mtlClearColor
	if t.clear.color {
		a.loadAction = mtlLoadActionClear
		c = mtlClearColor{
			red:   float64(t.clear.rgba[0]),
			green: float64(t.clear.rgba[1]),
			blue:  float64(t.clear.rgba[2]),
			alpha: float64(t.clear.rgba[3]),
		}
	}
	t.clear = pendingClear{}
	return a, c
}

// depthAttachments returns the depth attachment and the stencil attachment of a render pass that draws
// into the depth texture t, with their clear values. It takes the pending clear: the pass clears each
// part that waits and loads the other one, and it stores both.
func (t *textureMetal) depthAttachments() (depth, stencil mtlRenderPassAttachment, z float64, s uint32) {
	depth = mtlRenderPassAttachment{texture: t.tex, loadAction: mtlLoadActionLoad, storeAction: mtlStoreActionStore}
	stencil = depth
	if t.clear.depth {
		depth.loadAction, z = mtlLoadActionClear, float64(t.clear.z)
	}
	if t.clear.stencil {
		stencil.loadAction, s = mtlLoadActionClear, uint32(t.clear.s)
	}
	t.clear = pendingClear{}
	return depth, stencil, z, s
}

// passDescriptor returns the descriptor of a render pass that draws into target and, when depth is not
// nil, into the depth texture depth. Target is nil for a pass of the depth texture alone. It takes the
// pending clears of both.
func passDescriptor(target, depth *textureMetal) *mtlRenderPassDescriptor {
	desc := &mtlRenderPassDescriptor{}
	if target != nil {
		desc.color, desc.clearColor = target.colorAttachment()
	}
	if depth != nil {
		desc.depth, desc.stencil, desc.clearDepth, desc.clearStencil = depth.depthAttachments()
	}
	return desc
}

// resolve encodes the pending clear of t, if one waits, as a render pass of its own. A command that
// reads the texture, or that writes a part of it, calls it first.
func (d *DeviceMetal) resolve(t *textureMetal) error {
	if !t.clear.any() {
		return nil
	}
	cb, err := d.reserveEncoder()
	if err != nil {
		return err
	}
	var desc *mtlRenderPassDescriptor
	if t.desc.Format.Depth() {
		desc = passDescriptor(nil, t)
	} else {
		desc = passDescriptor(t, nil)
	}
	enc := cb.renderCommandEncoder(desc)
	if enc.id == 0 {
		d.fail(packageError("the command buffer returned no render encoder"))
		return d.lost
	}
	enc.endEncoding()
	enc.release()
	t.used = d.serial
	return nil
}

// Update copies the rectangle r of p to the texture. The rows of p are stride bytes apart. An empty
// rectangle changes nothing.
//
// The texels go through staging buffers of mtlStorageModeShared, which hold only the texels of each
// row, at rows of a multiple of stagingAlign bytes. So the stride of p needs no alignment, and a stride
// of 16 MiB takes no memory for its padding.
func (t *textureMetal) Update(r image.Rectangle, p []byte, stride int) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Format.Depth() {
		return errors.New("metal: Update of a depth texture is not supported")
	}
	if r.Empty() {
		return nil
	}
	if !r.In(t.bounds()) {
		return fmt.Errorf("metal: update rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row || stride > maxUpdateStride {
		return fmt.Errorf("metal: update stride %d is outside %d to %d", stride, row, maxUpdateStride)
	}
	// The int64 values hold the largest stride times the largest row count.
	need := int64(stride)*int64(h-1) + int64(row)
	if int64(len(p)) < need {
		return fmt.Errorf("metal: update data has %d bytes, needs %d", len(p), need)
	}
	d := t.dev
	return d.do(func() error {
		pitch := alignUp(row, stagingAlign)
		band := max(maxStagingBytes/pitch, 1)
		fullSingleBand := r == t.bounds() && h <= band
		if !fullSingleBand {
			// A partial update, or a multi-band full update that could fail on a later band, resolves
			// any pending clear first so unwritten texels keep the cleared value.
			if err := d.resolve(t); err != nil {
				return err
			}
		}
		for y := 0; y < h; y += band {
			rows := min(band, h-y)
			staging, mem, err := d.newSharedBuffer(pitch * rows)
			if err != nil {
				return err
			}
			for i := range rows {
				src := (y + i) * stride
				copy(mem[i*pitch:i*pitch+row], p[src:src+row])
			}
			enc, err := d.blitEncoder()
			if err != nil {
				staging.release()
				return err
			}
			if fullSingleBand {
				// Staging and blit encoder succeeded; this single copy overwrites every texel.
				t.clear = pendingClear{}
			}
			enc.copyFromBufferToTexture(staging, 0, pitch, pitch*rows,
				mtlSize{width: uintptr(w), height: uintptr(rows), depth: 1},
				t.tex, mtlOrigin{x: uintptr(r.Min.X), y: uintptr(r.Min.Y + y)})
			// The command buffer keeps the staging buffer until the GPU ran the copy.
			staging.release()
			t.used = d.serial
			d.blits++
			d.pendingBytes += pitch * rows
			d.settle()
		}
		return nil
	})
}

// Clear sets every texel to the color c. The texture needs UsageRenderTarget.
func (t *textureMetal) Clear(c [4]float32) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return errors.New("metal: Clear needs a texture with UsageRenderTarget")
	}
	d := t.dev
	if d.pass.target == t {
		withAutoreleasePool(d.endEncoding)
	}
	t.clear = pendingClear{color: true, rgba: c}
	return nil
}

// ClearDepthStencil sets the parts of every texel that c selects, and keeps the other part. The texture
// needs UsageDepthStencil.
func (t *textureMetal) ClearDepthStencil(c gpu3d.DepthStencilClear) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Usage&gpu3d.UsageDepthStencil == 0 {
		return errors.New("metal: ClearDepthStencil needs a texture with UsageDepthStencil")
	}
	d := t.dev
	if d.pass.depth == t {
		withAutoreleasePool(d.endEncoding)
	}
	if c.Depth {
		t.clear.depth, t.clear.z = true, c.Z
	}
	if c.Stencil {
		t.clear.stencil, t.clear.s = true, c.S
	}
	return nil
}

// Read returns the rectangle r of the texture with rows of stride bytes. The padding is 0. For a format
// without alpha, the alpha byte is 255.
//
// Read commits the commands and waits until the GPU ran them. It returns no texel when a command buffer
// failed.
func (t *textureMetal) Read(r image.Rectangle, stride int) ([]byte, error) {
	if err := t.ready(); err != nil {
		return nil, err
	}
	if t.desc.Format.Depth() {
		return nil, errors.New("metal: Read of a depth texture is not supported")
	}
	if r.Empty() {
		return []byte{}, nil
	}
	if !r.In(t.bounds()) {
		return nil, fmt.Errorf("metal: read rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row {
		return nil, fmt.Errorf("metal: read stride %d is less than %d", stride, row)
	}
	// The division cannot overflow, and it keeps stride*h at or below the limit.
	if stride > maxReadBytes/h {
		return nil, fmt.Errorf("metal: read of %d rows with stride %d is above %d bytes", h, stride, maxReadBytes)
	}
	d := t.dev
	var out []byte
	err := d.do(func() error {
		if err := d.resolve(t); err != nil {
			return err
		}
		pitch := alignUp(row, stagingAlign)
		band := min(max(maxStagingBytes/pitch, 1), h)
		staging, mem, err := d.newSharedBuffer(pitch * band)
		if err != nil {
			return err
		}
		defer staging.release()
		pixels := make([]byte, stride*h)
		for y := 0; y < h; y += band {
			rows := min(band, h-y)
			enc, err := d.blitEncoder()
			if err != nil {
				return err
			}
			enc.copyFromTextureToBuffer(t.tex,
				mtlOrigin{x: uintptr(r.Min.X), y: uintptr(r.Min.Y + y)},
				mtlSize{width: uintptr(w), height: uintptr(rows), depth: 1},
				staging, 0, pitch, pitch*rows)
			t.used = d.serial
			// A failed command buffer leaves the staging buffer as it was, so its bytes are not texels.
			if err := d.finish(); err != nil {
				return err
			}
			for i := range rows {
				dst := (y + i) * stride
				copy(pixels[dst:dst+row], mem[i*pitch:i*pitch+row])
			}
		}
		if unusedAlpha(t.desc.Format) {
			for y := range h {
				for x := range w {
					pixels[y*stride+4*x+3] = 255
				}
			}
		}
		out = pixels
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Close releases the view and the texture. A command that is encoded before uses the texture all the
// same. A second call does nothing.
func (t *textureMetal) Close() {
	if t.tex.id == 0 {
		return
	}
	d := t.dev
	withAutoreleasePool(func() {
		if d.open && (d.pass.target == t || d.pass.depth == t) {
			d.endEncoding()
		}
		t.view.release()
		t.view = mtlTexture{}
		t.tex.release()
		t.tex = mtlTexture{}
		t.clear = pendingClear{}
		if d.open && d.inUse(t.used) {
			cost := d.TextureMemoryBytes(t.desc)
			d.pendingBytes += cost
			if cost > maxTotalPendingBytes {
				_ = d.waitUntilDone(t.used)
			} else {
				d.settle()
			}
		}
	})
}
