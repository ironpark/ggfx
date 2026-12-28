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

//go:build linux && (amd64 || arm64)

package vulkan

import (
	"errors"
	"fmt"
	"image"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxUpdateStride is the largest row length of a texture update, in bytes.
	maxUpdateStride = 1 << 24
	// maxReadBytes is the largest output of a texture read, in bytes. It is the largest transfer of the
	// design.
	maxReadBytes = 64 << 20
	// maxStagingBytes is the largest staging buffer of a texture update or of a texture read. A larger
	// transfer goes in bands of rows, one staging buffer after the other. One row of the widest texture
	// has 64 KiB, so a band has at least one row.
	maxStagingBytes = 32 << 20
)

var (
	_ gpu3d.Buffer  = (*bufferVulkan)(nil)
	_ gpu3d.Texture = (*textureVulkan)(nil)
)

// bufferVulkan is a Vulkan buffer in memory that the host maps. It implements gpu3d.Buffer.
//
// The GPU reads a mapped buffer when it runs a draw, not when the draw is recorded. So an update of a
// buffer that a recorded draw reads does not write that buffer: it writes a new buffer with the same
// bytes, and the next draws read the new one. The old buffer lives until the GPU ran its draws.
type bufferVulkan struct {
	dev    *DeviceVulkan
	desc   gpu3d.BufferDesc
	closed bool
	buffer vkBuffer // 0 after Close of the buffer or of the device
	al     allocation
	mem    []byte // the mapped bytes of the buffer
	// used is the number of the last command buffer with a draw that reads the buffer, or 0.
	used uint64
}

// pendingClear is the clear of a texture that no command buffer holds yet. The device records it with
// the next command that reads or writes the texture: as the load operation of the rendering that draws
// into the texture, or as a rendering of its own. So a clear before the draws of a frame costs no
// rendering.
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

// textureVulkan is a Vulkan 2D image with one mip level. It implements gpu3d.Texture. Every color
// texture is a color attachment of Vulkan, also one without gpu3d.UsageRenderTarget, because a
// rendering clears it.
type textureVulkan struct {
	dev    *DeviceVulkan
	desc   gpu3d.TextureDesc
	closed bool
	format vkFormat
	image  vkImage // 0 after Close of the texture or of the device
	al     allocation
	// view is the view of a rendering: every aspect of the image. A shader reads it for a color
	// texture. sampleView is what a shader reads of a depth texture: the depth aspect, which gives
	// (D, 0, 0, 1). It is 0 for a color texture.
	view, sampleView vkImageView
	// viewID names the view that a shader reads in the key of a descriptor set.
	viewID uint64
	state  imageState
	clear  pendingClear
	// used is the number of the last command buffer that reads or writes the texture, or 0.
	used uint64
}

// ready returns an error when the buffer or its device is closed, or when the device is lost.
func (b *bufferVulkan) ready() error {
	if b.closed {
		return errors.New("vulkan: buffer is closed")
	}
	return b.dev.ready()
}

// ready returns an error when the texture or its device is closed, or when the device is lost.
func (t *textureVulkan) ready() error {
	if t.closed {
		return errors.New("vulkan: texture is closed")
	}
	return t.dev.ready()
}

// bounds returns the rectangle of all texels of the texture.
func (t *textureVulkan) bounds() image.Rectangle {
	return image.Rect(0, 0, t.desc.Width, t.desc.Height)
}

// aspects returns the aspects of the image: color, or depth and stencil.
func (t *textureVulkan) aspects() uint32 {
	if t.desc.Format.Depth() {
		return vkImageAspectDepthBit | vkImageAspectStencilBit
	}
	return vkImageAspectColorBit
}

// sampled returns the view that a shader reads.
func (t *textureVulkan) sampled() vkImageView {
	if t.sampleView != 0 {
		return t.sampleView
	}
	return t.view
}

// extent returns the size of the image.
func (t *textureVulkan) extent() vkExtent2D {
	return vkExtent2D{width: uint32(t.desc.Width), height: uint32(t.desc.Height)}
}

// bufferUsageOf returns the Vulkan usage of a buffer with the gpu3d usage.
func bufferUsageOf(usage gpu3d.Usage) uint32 {
	var u uint32
	if usage&gpu3d.UsageVertex != 0 {
		u |= vkBufferUsageVertexBufferBit
	}
	if usage&gpu3d.UsageIndex != 0 {
		u |= vkBufferUsageIndexBufferBit
	}
	if u == 0 {
		// Vulkan has no buffer without a usage. No draw binds such a buffer.
		u = vkBufferUsageVertexBufferBit
	}
	return u
}

// NewBuffer creates a buffer of zeros. The buffer has no constant usage: the constants of a draw are
// bytes of the draw call.
func (d *DeviceVulkan) NewBuffer(desc gpu3d.BufferDesc) (gpu3d.Buffer, error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if desc.Usage&gpu3d.UsageConstant != 0 {
		return nil, errors.New("vulkan: buffer with UsageConstant is not supported")
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	buffer, al, err := d.newHostBuffer(desc.Size, bufferUsageOf(desc.Usage), hostWriteMemory)
	if err != nil {
		return nil, err
	}
	b := &bufferVulkan{dev: d, desc: desc, buffer: buffer, al: al}
	// The memory can be that of a closed resource, so the buffer never shows older memory of the GPU.
	b.mem = b.al.bytes()[:desc.Size]
	clear(b.mem)
	if err := d.mem.flush(b.al, 0, desc.Size); err != nil {
		d.destroyHostBuffer(b.buffer, b.al)
		return nil, d.check(err)
	}
	d.buffers[b] = struct{}{}
	return b, nil
}

// cost returns the bytes that the buffer counts for in the pending bytes of the device.
func (b *bufferVulkan) cost() int {
	return max(b.desc.Size, gpu3d.MinResourceBytes)
}

// write copies p to the mapped bytes at off and makes them visible to the GPU.
//
// A flush that failed loses the device. The mapped bytes hold p then, and the GPU can see the bytes
// before, so the buffer of the GPU and the copy that the caller keeps of it can differ: a caller that
// tests each index against its copy would draw with other indexes. A later flush of bytes next to
// them would also show the bytes that the caller took as not written. No draw may read such a buffer,
// and the device has no way to make the two the same again.
func (b *bufferVulkan) write(off int, p []byte) error {
	copy(b.mem[off:], p)
	d := b.dev
	if err := d.mem.flush(b.al, off, len(p)); err != nil {
		d.fail(err)
		return d.lost
	}
	return nil
}

// Update copies p to the buffer at byte offset off. The range must lie inside the buffer. A draw that
// is recorded before the update reads the bytes before the update.
func (b *bufferVulkan) Update(off int, p []byte) error {
	if err := b.ready(); err != nil {
		return err
	}
	if off < 0 {
		return fmt.Errorf("vulkan: buffer offset %d is negative", off)
	}
	// Subtracting the offset cannot overflow, because the offset is not negative.
	if len(p) > b.desc.Size-off {
		return fmt.Errorf("vulkan: %d bytes at offset %d are outside the %d byte buffer", len(p), off, b.desc.Size)
	}
	if len(p) == 0 {
		return nil
	}
	d := b.dev
	if !d.inUse(b.used) {
		return b.write(off, p)
	}
	// A draw that the GPU did not run yet reads the buffer. If a new buffer would exceed the pending
	// budget (for example, a single 256 MiB buffer), wait for the commands that use it and update it in
	// place, so the peak of the GPU memory does not double.
	cost := b.cost()
	if cost > maxPendingBytes || d.inflightBytes+d.pendingBytes+cost > maxTotalPendingBytes {
		if err := d.waitUntilDone(b.used); err != nil {
			return err
		}
		return b.write(off, p)
	}
	buffer, al, err := d.newHostBuffer(b.desc.Size, bufferUsageOf(b.desc.Usage), hostWriteMemory)
	if err != nil {
		return err
	}
	mem := al.bytes()[:b.desc.Size]
	copy(mem[:off], b.mem[:off])
	copy(mem[off:], p)
	copy(mem[off+len(p):], b.mem[off+len(p):])
	if err := d.mem.flush(al, 0, b.desc.Size); err != nil {
		d.destroyHostBuffer(buffer, al)
		return d.check(err)
	}
	oldBuffer, oldAlloc := b.buffer, b.al
	d.retire(b.used, cost, func() { d.destroyHostBuffer(oldBuffer, oldAlloc) })
	b.buffer, b.al, b.mem, b.used = buffer, al, mem, 0
	d.settle()
	return nil
}

// destroy destroys the Vulkan buffer at once. No command buffer that did not complete uses it.
func (b *bufferVulkan) destroy() {
	if b.buffer == 0 {
		return
	}
	b.dev.destroyHostBuffer(b.buffer, b.al)
	b.buffer, b.al, b.mem = 0, allocation{}, nil
}

// Close releases the buffer. A draw that is recorded before reads the buffer all the same: the device
// destroys the buffer when the GPU ran that draw. A second call does nothing.
func (b *bufferVulkan) Close() {
	if b.closed {
		return
	}
	b.closed = true
	d := b.dev
	if !d.open || b.buffer == 0 {
		// Close of the device destroyed the buffer.
		return
	}
	delete(d.buffers, b)
	buffer, al := b.buffer, b.al
	b.buffer, b.al, b.mem = 0, allocation{}, nil
	d.retire(b.used, b.cost(), func() { d.destroyHostBuffer(buffer, al) })
	d.settle()
}

// formatOf returns the Vulkan format of the texture of a format. The X formats share the format of
// their A formats, and FormatD24S8 is the depth format of the device. It returns false for a format
// that is not a color format or a depth format.
func (d *DeviceVulkan) formatOf(f gpu3d.Format) (vkFormat, bool) {
	switch f {
	case gpu3d.FormatRGBA8, gpu3d.FormatRGBX8:
		return vkFormatR8G8B8A8Unorm, true
	case gpu3d.FormatBGRA8, gpu3d.FormatBGRX8:
		return vkFormatB8G8R8A8Unorm, true
	case gpu3d.FormatR8:
		return vkFormatR8Unorm, true
	case gpu3d.FormatRGBA16F:
		return vkFormatR16G16B16A16Sfloat, true
	case gpu3d.FormatD24S8:
		return d.depthFormat, true
	}
	return 0, false
}

// unusedAlpha reports whether the alpha byte of f is not used.
func unusedAlpha(f gpu3d.Format) bool {
	return f == gpu3d.FormatRGBX8 || f == gpu3d.FormatBGRX8
}

// NewTexture creates a 2D texture of zeros with one mip level. The zeros are a pending clear, see
// pendingClear.
func (d *DeviceVulkan) NewTexture(desc gpu3d.TextureDesc) (_ gpu3d.Texture, ferr error) {
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.ready(); err != nil {
		return nil, err
	}
	format, ok := d.formatOf(desc.Format)
	if !ok {
		return nil, fmt.Errorf("vulkan: texture format %d has no Vulkan format", desc.Format)
	}
	t := &textureVulkan{dev: d, desc: desc, format: format}
	usage := uint32(vkImageUsageColorAttachmentBit | vkImageUsageSampledBit | vkImageUsageTransferSrcBit | vkImageUsageTransferDstBit)
	t.clear = pendingClear{color: true}
	if desc.Format.Depth() {
		// A depth texture has no update, no read, and no copy, so it needs no transfer usage.
		usage = vkImageUsageDepthStencilAttachmentBit | vkImageUsageSampledBit
		t.clear = pendingClear{depth: true, stencil: true}
	}
	defer func() {
		if ferr != nil {
			t.destroy()
			ferr = d.check(ferr)
		}
	}()
	image, err := d.dev.createImage(&vkImageCreateInfo{
		sType:         vkStructureTypeImageCreateInfo,
		imageType:     vkImageType2D,
		format:        format,
		extent:        vkExtent3D{width: uint32(desc.Width), height: uint32(desc.Height), depth: 1},
		mipLevels:     1,
		arrayLayers:   1,
		samples:       vkSampleCount1Bit,
		tiling:        vkImageTilingOptimal,
		usage:         usage,
		sharingMode:   vkSharingModeExclusive,
		initialLayout: vkImageLayoutUndefined,
	})
	if err != nil {
		return nil, err
	}
	// Each field takes its object only after the function that creates it succeeded: destroy takes a
	// field that is not 0 as an object of the texture.
	t.image = image
	al, err := d.mem.allocImage(t.image)
	if err != nil {
		return nil, err
	}
	t.al = al
	// Each view has the identity mapping of the components. A shader reads (D, 0, 0, 1) of a view of
	// the depth aspect, and the decoder applies the swizzle of a format without alpha in the shader.
	viewInfo := &vkImageViewCreateInfo{
		sType:            vkStructureTypeImageViewCreateInfo,
		image:            t.image,
		viewType:         vkImageViewType2D,
		format:           format,
		subresourceRange: vkImageSubresourceRange{aspectMask: t.aspects(), levelCount: 1, layerCount: 1},
	}
	view, err := d.dev.createImageView(viewInfo)
	if err != nil {
		return nil, err
	}
	t.view = view
	if desc.Format.Depth() {
		viewInfo.subresourceRange.aspectMask = vkImageAspectDepthBit
		sampleView, err := d.dev.createImageView(viewInfo)
		if err != nil {
			return nil, err
		}
		t.sampleView = sampleView
	}
	t.viewID = d.newID()
	d.textures[t] = struct{}{}
	return t, nil
}

// destroy destroys the views and the image at once and frees the memory. No command buffer that did
// not complete uses them.
func (t *textureVulkan) destroy() {
	destroyImage(t.dev, t.image, t.view, t.sampleView, t.al)
	t.image, t.view, t.sampleView, t.al = 0, 0, 0, allocation{}
	t.clear = pendingClear{}
}

// destroyImage destroys the views and the image and frees the memory of the image.
func destroyImage(d *DeviceVulkan, img vkImage, view, sampleView vkImageView, al allocation) {
	if sampleView != 0 {
		d.dev.destroyImageView(sampleView)
	}
	if view != 0 {
		d.dev.destroyImageView(view)
	}
	if img != 0 {
		d.dev.destroyImage(img)
	}
	d.mem.free(al)
}

// attachment fills the attachment a of a rendering that draws into the view of the layout. With clear
// the rendering clears the attachment to value, and it loads the attachment otherwise. It stores the
// attachment in both cases.
func attachment(a *vkRenderingAttachmentInfo, view vkImageView, layout uint32, clear bool, value vkClearValue) {
	*a = vkRenderingAttachmentInfo{
		sType:       vkStructureTypeRenderingAttachmentInfo,
		imageView:   view,
		imageLayout: layout,
		loadOp:      vkAttachmentLoadOpLoad,
		storeOp:     vkAttachmentStoreOpStore,
	}
	if clear {
		a.loadOp, a.clearValue = vkAttachmentLoadOpClear, value
	}
}

// beginPass records the barriers of the targets and begins a rendering that draws into target and,
// when depth is not nil, into the depth texture depth. Target is nil for a rendering of the depth
// texture alone. The rendering takes the pending clears of both: it clears each part that waits and
// loads the other ones. Its area is the whole target, so a clear never leaves a part of a texture.
// The caller reserved the rendering, see reservePass.
func (d *DeviceVulkan) beginPass(target, depth *textureVulkan) {
	r := &d.rendering
	r.info = vkRenderingInfo{sType: vkStructureTypeRenderingInfo, layerCount: 1}
	serial := d.serial
	if target != nil {
		d.transition(target, useColorTarget)
		c := target.clear
		attachment(&r.color, target.view, vkImageLayoutColorAttachmentOptimal, c.color, clearColor(c.rgba[0], c.rgba[1], c.rgba[2], c.rgba[3]))
		r.info.renderArea.extent = target.extent()
		r.info.colorAttachmentCount, r.info.pColorAttachments = 1, unsafe.Pointer(&r.color)
		target.clear, target.used = pendingClear{}, serial
	}
	if depth != nil {
		d.transition(depth, useDepthTarget)
		c := depth.clear
		value := clearDepthStencil(c.z, uint32(c.s))
		attachment(&r.depth, depth.view, vkImageLayoutDepthStencilAttachmentOptimal, c.depth, value)
		attachment(&r.stencil, depth.view, vkImageLayoutDepthStencilAttachmentOptimal, c.stencil, value)
		r.info.renderArea.extent = depth.extent()
		r.info.pDepthAttachment, r.info.pStencilAttachment = unsafe.Pointer(&r.depth), unsafe.Pointer(&r.stencil)
		depth.clear, depth.used = pendingClear{}, serial
	}
	d.dev.cmdBeginRendering(d.cb, &r.info)
	d.pass = renderPass{open: true, target: target, depth: depth}
}

// resolve records the pending clear of t, if one waits, as a rendering of its own. A command that
// reads the texture, or that writes a part of it, calls it first.
func (d *DeviceVulkan) resolve(t *textureVulkan) error {
	if !t.clear.any() {
		return nil
	}
	if err := d.reservePass(); err != nil {
		return err
	}
	if t.desc.Format.Depth() {
		d.beginPass(nil, t)
	} else {
		d.beginPass(t, nil)
	}
	d.endPass()
	return nil
}

// Update copies the rectangle r of p to the texture. The rows of p are stride bytes apart. An empty
// rectangle changes nothing.
//
// The texels go through staging buffers in memory that the host maps, which hold only the texels of
// each row. So the stride of p needs no alignment, and a stride of 16 MiB takes no memory for its
// padding.
func (t *textureVulkan) Update(r image.Rectangle, p []byte, stride int) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Format.Depth() {
		return errors.New("vulkan: Update of a depth texture is not supported")
	}
	if r.Empty() {
		return nil
	}
	if !r.In(t.bounds()) {
		return fmt.Errorf("vulkan: update rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row || stride > maxUpdateStride {
		return fmt.Errorf("vulkan: update stride %d is outside %d to %d", stride, row, maxUpdateStride)
	}
	// The int64 values hold the largest stride times the largest row count.
	need := int64(stride)*int64(h-1) + int64(row)
	if int64(len(p)) < need {
		return fmt.Errorf("vulkan: update data has %d bytes, needs %d", len(p), need)
	}
	d := t.dev
	band := max(maxStagingBytes/row, 1)
	fullSingleBand := r == t.bounds() && h <= band
	if !fullSingleBand {
		// A partial update, or a full update of several bands that could fail on a later band, resolves
		// a pending clear first, so the texels that it does not write keep the cleared value.
		if err := d.resolve(t); err != nil {
			return err
		}
	}
	for y := 0; y < h; y += band {
		rows := min(band, h-y)
		size := row * rows
		staging, al, err := d.newHostBuffer(size, vkBufferUsageTransferSrcBit, hostWriteMemory)
		if err != nil {
			return err
		}
		mem := al.bytes()
		for i := range rows {
			src := (y + i) * stride
			copy(mem[i*row:(i+1)*row], p[src:src+row])
		}
		err = d.mem.flush(al, 0, size)
		if err == nil {
			err = d.transfer()
		}
		if err != nil {
			d.destroyHostBuffer(staging, al)
			return d.check(err)
		}
		if fullSingleBand {
			// The staging buffer and the command buffer exist, and this one copy writes every texel.
			t.clear = pendingClear{}
		}
		d.transition(t, useTransferDst)
		d.regions[0] = vkBufferImageCopy{
			imageSubresource: vkImageSubresourceLayers{aspectMask: vkImageAspectColorBit, layerCount: 1},
			imageOffset:      vkOffset3D{x: int32(r.Min.X), y: int32(r.Min.Y + y)},
			imageExtent:      vkExtent3D{width: uint32(w), height: uint32(rows), depth: 1},
		}
		d.dev.cmdCopyBufferToImage(d.cb, staging, t.image, vkImageLayoutTransferDstOptimal, d.regions[:])
		t.used = d.serial
		d.blits++
		// The copy reads the staging buffer when the GPU runs it.
		d.retire(d.serial, size, func() { d.destroyHostBuffer(staging, al) })
		d.settle()
	}
	return nil
}

// Clear sets every texel to the color c. The texture needs UsageRenderTarget.
func (t *textureVulkan) Clear(c [4]float32) error {
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Usage&gpu3d.UsageRenderTarget == 0 {
		return errors.New("vulkan: Clear needs a texture with UsageRenderTarget")
	}
	d := t.dev
	if d.pass.target == t {
		d.endPass()
	}
	t.clear = pendingClear{color: true, rgba: c}
	return nil
}

// ClearDepthStencil sets the parts of every texel that c selects, and keeps the other part. The texture
// needs UsageDepthStencil.
func (t *textureVulkan) ClearDepthStencil(c gpu3d.DepthStencilClear) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := t.ready(); err != nil {
		return err
	}
	if t.desc.Usage&gpu3d.UsageDepthStencil == 0 {
		return errors.New("vulkan: ClearDepthStencil needs a texture with UsageDepthStencil")
	}
	d := t.dev
	if d.pass.depth == t {
		d.endPass()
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
// Read submits the commands and waits until the GPU ran them. It returns no texel when a command buffer
// failed.
func (t *textureVulkan) Read(r image.Rectangle, stride int) ([]byte, error) {
	if err := t.ready(); err != nil {
		return nil, err
	}
	if t.desc.Format.Depth() {
		return nil, errors.New("vulkan: Read of a depth texture is not supported")
	}
	if r.Empty() {
		return []byte{}, nil
	}
	if !r.In(t.bounds()) {
		return nil, fmt.Errorf("vulkan: read rectangle %v is outside the %v texture", r, t.bounds())
	}
	w, h := r.Dx(), r.Dy()
	row := w * t.desc.Format.Size() // bytes of the texels of one row
	if stride < row {
		return nil, fmt.Errorf("vulkan: read stride %d is less than %d", stride, row)
	}
	// The division cannot overflow, and it keeps stride*h at or below the limit.
	if stride > maxReadBytes/h {
		return nil, fmt.Errorf("vulkan: read of %d rows with stride %d is above %d bytes", h, stride, maxReadBytes)
	}
	d := t.dev
	if err := d.resolve(t); err != nil {
		return nil, err
	}
	band := min(max(maxStagingBytes/row, 1), h)
	pixels := make([]byte, stride*h)
	for y := 0; y < h; y += band {
		rows := min(band, h-y)
		if err := t.readBand(pixels[y*stride:], image.Rect(r.Min.X, r.Min.Y+y, r.Max.X, r.Min.Y+y+rows), stride); err != nil {
			return nil, err
		}
	}
	if unusedAlpha(t.desc.Format) {
		for y := range h {
			for x := range w {
				pixels[y*stride+4*x+3] = 255
			}
		}
	}
	return pixels, nil
}

// readBand copies the texels of the rectangle r to out with rows of stride bytes. The texels go
// through a staging buffer of their size. Each band has a staging buffer of its own, so no copy
// writes a buffer that the host read before.
func (t *textureVulkan) readBand(out []byte, r image.Rectangle, stride int) error {
	d := t.dev
	rows := r.Dy()
	row := r.Dx() * t.desc.Format.Size()
	size := row * rows
	staging, al, err := d.newHostBuffer(size, vkBufferUsageTransferDstBit, hostReadMemory)
	if err != nil {
		return err
	}
	if err := d.transfer(); err != nil {
		// No command uses the buffer.
		d.destroyHostBuffer(staging, al)
		return err
	}
	// The copy writes the staging buffer when the GPU runs it. finish below waits for the copy, so the
	// buffer has no user when the function returns, and retire destroys it at once. After a wait that
	// failed, the GPU can still run the copy, and the buffer joins the queue of retired objects: it
	// lives until the fence of the command buffer is signaled, or until Close.
	defer d.retire(d.serial, size, func() { d.destroyHostBuffer(staging, al) })
	d.transition(t, useTransferSrc)
	d.regions[0] = vkBufferImageCopy{
		imageSubresource: vkImageSubresourceLayers{aspectMask: vkImageAspectColorBit, layerCount: 1},
		imageOffset:      vkOffset3D{x: int32(r.Min.X), y: int32(r.Min.Y)},
		imageExtent:      vkExtent3D{width: uint32(r.Dx()), height: uint32(rows), depth: 1},
	}
	d.dev.cmdCopyImageToBuffer(d.cb, t.image, vkImageLayoutTransferSrcOptimal, staging, d.regions[:])
	d.hostReadBarrier(staging, size)
	t.used = d.serial
	d.blits++
	// A failed command buffer leaves the staging buffer as it was, so its bytes are not texels.
	if err := d.finish(); err != nil {
		return err
	}
	if err := d.mem.invalidate(al, 0, size); err != nil {
		return d.check(err)
	}
	mem := al.bytes()
	for i := range rows {
		copy(out[i*stride:i*stride+row], mem[i*row:(i+1)*row])
	}
	return nil
}

// Close releases the texture. A command that is recorded before uses the texture all the same: the
// device destroys the views and the image when the GPU ran that command. A second call does nothing.
func (t *textureVulkan) Close() {
	if t.closed {
		return
	}
	t.closed = true
	d := t.dev
	if !d.open || t.image == 0 {
		// Close of the device destroyed the texture.
		return
	}
	if d.pass.target == t || d.pass.depth == t {
		d.endPass()
	}
	delete(d.textures, t)
	img, view, sampleView, al := t.image, t.view, t.sampleView, t.al
	t.image, t.view, t.sampleView, t.al = 0, 0, 0, allocation{}
	t.clear = pendingClear{}
	cost := d.TextureMemoryBytes(t.desc)
	d.retire(t.used, cost, func() { destroyImage(d, img, view, sampleView, al) })
	if cost > maxTotalPendingBytes {
		_ = d.waitUntilDone(t.used)
	} else {
		d.settle()
	}
}
