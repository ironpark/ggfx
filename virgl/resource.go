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

package virgl

import (
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Limits of the resource table. Each value is an inclusive bound.
const (
	maxResources    = 65536     // resources of one family
	maxTotalBytes   = 1 << 30   // bytes that all resources of one family count, see resourceTable.charge
	maxBufferBytes  = 256 << 20 // largest buffer, in bytes
	maxTextureSide  = 8192      // largest texture width and height
	maxTextureBytes = 256 << 20 // largest texture, in bytes
)

// resourceKind tells what a resource record holds.
type resourceKind uint8

const (
	kindBuffer       resourceKind = iota // bytes in Go memory and a GPU buffer
	kindTexture                          // a color texture with a GPU object
	kindDepth                            // a depth record without a GPU object
	kindDepthTexture                     // a depth and stencil texture with a GPU object
)

// resource is one guest resource: a buffer, a color texture, a depth texture, or a depth record without
// a GPU object.
type resource struct {
	args vtest.ResourceArgs
	kind resourceKind // kindBuffer, kindTexture, kindDepth, kindDepthTexture
	data []byte       // the bytes of a buffer
	buf  gpu3d.Buffer // nil before the first use
	tex  gpu3d.Texture

	// memBytes is the bytes that the record counts against the total of its family. create sets it once, so
	// unref gives back the same number, also when the estimate of the device changes.
	memBytes int64

	holders int // decoders of the family that have the resource attached
}

// resourceTable holds the resources of one family and the device that creates their GPU objects.
type resourceTable struct {
	dev   gpu3d.Device
	items map[uint32]*resource
	total int64 // bytes that all resources count
}

// newResourceTable returns an empty table that creates GPU objects on dev.
func newResourceTable(dev gpu3d.Device) *resourceTable {
	return &resourceTable{dev: dev, items: make(map[uint32]*resource)}
}

// errZeroHandle is the error for the handle 0 in RESOURCE_CREATE.
var errZeroHandle = errors.New("virgl: resource 0: handle 0 is not allowed")

// create adds the resource of a RESOURCE_CREATE message. It changes nothing when it returns an error.
func (t *resourceTable) create(a vtest.ResourceArgs) error {
	if a.Handle == 0 {
		return errZeroHandle
	}
	if _, ok := t.items[a.Handle]; ok {
		return fmt.Errorf("virgl: resource %d: handle is already in use", a.Handle)
	}
	if len(t.items) >= maxResources {
		return fmt.Errorf("virgl: resource %d: the family holds %d resources, the limit is %d", a.Handle, len(t.items), maxResources)
	}
	kind, err := validateArgs(a)
	if err != nil {
		return err
	}
	r := &resource{args: a, kind: kind}
	r.memBytes = t.charge(r)
	if t.total+r.memBytes > maxTotalBytes {
		return fmt.Errorf("virgl: resource %d: the total would be %d bytes, the limit is %d", a.Handle, t.total+r.memBytes, maxTotalBytes)
	}
	// The bytes count before the device creates the object, and a failure gives them back.
	t.total += r.memBytes
	switch kind {
	case kindBuffer:
		r.data = make([]byte, a.Width)
	case kindTexture:
		tex, err := t.dev.NewTexture(r.textureDesc())
		if err != nil {
			t.total -= r.memBytes
			return fmt.Errorf("virgl: resource %d: new texture: %w", a.Handle, err)
		}
		r.tex = tex
	case kindDepthTexture:
		tex, err := t.dev.NewTexture(r.textureDesc())
		if err != nil {
			t.total -= r.memBytes
			return fmt.Errorf("virgl: resource %d: new depth texture: %w", a.Handle, err)
		}
		r.tex = tex
	}
	t.items[a.Handle] = r
	return nil
}

// unref removes a resource and closes its GPU objects. The family gets back the bytes that create counted.
func (t *resourceTable) unref(handle uint32) error {
	r, err := t.lookup(handle)
	if err != nil {
		return err
	}
	r.closeGPU()
	t.total -= r.memBytes
	delete(t.items, handle)
	return nil
}

// put writes data to a transfer of a resource. The length of data must equal x.Size.
func (t *resourceTable) put(x vtest.Transfer, data []byte) error {
	r, err := t.transferRecord(x)
	if err != nil {
		return err
	}
	if uint64(len(data)) != uint64(x.Size) {
		return fmt.Errorf("virgl: resource %d: put has %d bytes, the transfer size is %d", x.Handle, len(data), x.Size)
	}
	if r.kind == kindBuffer {
		return r.putBuffer(x, data)
	}
	return r.putTexture(x, data)
}

// get returns a copy of the bytes of a transfer of a resource.
func (t *resourceTable) get(x vtest.Transfer) ([]byte, error) {
	r, err := t.transferRecord(x)
	if err != nil {
		return nil, err
	}
	if r.kind == kindBuffer {
		return r.getBuffer(x)
	}
	return r.getTexture(x)
}

// lookup returns the record of handle, or an error when no record has that handle.
func (t *resourceTable) lookup(handle uint32) (*resource, error) {
	r, ok := t.items[handle]
	if !ok {
		return nil, errUnknownResource(handle)
	}
	return r, nil
}

// errUnknownResource is the error for a handle that names no resource that the caller may use.
// A decoder returns it for a resource of the family that is not attached to it, too.
func errUnknownResource(handle uint32) error {
	return fmt.Errorf("virgl: resource %d: unknown handle", handle)
}

// gpuBuffer returns the GPU buffer of a buffer resource. The first call creates the buffer and uploads the bytes.
func (t *resourceTable) gpuBuffer(handle uint32) (gpu3d.Buffer, error) {
	r, err := t.lookup(handle)
	if err != nil {
		return nil, err
	}
	if r.kind == kindDepth {
		return nil, fmt.Errorf("virgl: resource %d: depth record has no GPU object", handle)
	}
	if r.kind != kindBuffer {
		return nil, fmt.Errorf("virgl: resource %d: not a buffer", handle)
	}
	if r.buf != nil {
		return r.buf, nil
	}
	buf, err := t.dev.NewBuffer(gpu3d.BufferDesc{
		Size:  int(r.args.Width),
		Usage: gpu3d.UsageVertex | gpu3d.UsageIndex,
	})
	if err != nil {
		return nil, fmt.Errorf("virgl: resource %d: new buffer: %w", handle, err)
	}
	if err := buf.Update(0, r.data); err != nil {
		buf.Close()
		return nil, fmt.Errorf("virgl: resource %d: upload buffer: %w", handle, err)
	}
	r.buf = buf
	return buf, nil
}

// bufferData returns the bytes of a buffer resource. The caller must not change them.
func (t *resourceTable) bufferData(handle uint32) ([]byte, error) {
	r, err := t.lookup(handle)
	if err != nil {
		return nil, err
	}
	if r.kind != kindBuffer {
		return nil, fmt.Errorf("virgl: resource %d: not a buffer", handle)
	}
	return r.data, nil
}

// colorTexture returns the GPU texture and the record of a color texture resource.
func (t *resourceTable) colorTexture(handle uint32) (gpu3d.Texture, *resource, error) {
	r, err := t.lookup(handle)
	if err != nil {
		return nil, nil, err
	}
	if r.kind == kindDepth {
		return nil, nil, fmt.Errorf("virgl: resource %d: depth record has no GPU object", handle)
	}
	if r.kind != kindTexture {
		return nil, nil, fmt.Errorf("virgl: resource %d: not a color texture", handle)
	}
	return r.tex, r, nil
}

// depthResource returns the record of a depth resource and its GPU texture. The texture is nil for a
// depth record.
func (t *resourceTable) depthResource(handle uint32) (gpu3d.Texture, *resource, error) {
	r, err := t.lookup(handle)
	if err != nil {
		return nil, nil, err
	}
	if r.kind != kindDepth && r.kind != kindDepthTexture {
		return nil, nil, fmt.Errorf("virgl: resource %d: not a depth resource", handle)
	}
	return r.tex, r, nil
}

// sampledTexture returns the GPU texture and the record of a color texture or a depth texture.
func (t *resourceTable) sampledTexture(handle uint32) (gpu3d.Texture, *resource, error) {
	r, err := t.lookup(handle)
	if err != nil {
		return nil, nil, err
	}
	switch r.kind {
	case kindTexture, kindDepthTexture:
		return r.tex, r, nil
	case kindDepth:
		return nil, nil, fmt.Errorf("virgl: resource %d: depth record has no GPU object", handle)
	}
	return nil, nil, fmt.Errorf("virgl: resource %d: not a color texture or a depth texture", handle)
}

// close closes every GPU object and empties the table. A second call does nothing.
func (t *resourceTable) close() {
	for _, r := range t.items {
		r.closeGPU()
	}
	clear(t.items)
	t.total = 0
}

// transferRecord returns the record of a transfer. It rejects an unknown handle, a depth record, a depth
// texture, and a level other than 0.
func (t *resourceTable) transferRecord(x vtest.Transfer) (*resource, error) {
	r, err := t.lookup(x.Handle)
	if err != nil {
		return nil, err
	}
	if r.kind == kindDepth {
		return nil, fmt.Errorf("virgl: resource %d: depth record has no data to transfer", x.Handle)
	}
	if r.kind == kindDepthTexture {
		return nil, fmt.Errorf("virgl: resource %d: depth texture has no data to transfer", x.Handle)
	}
	if x.Level != 0 {
		return nil, fmt.Errorf("virgl: resource %d: level %d, want 0", x.Handle, x.Level)
	}
	return r, nil
}

// depthTexelBytes is the number of bytes that a depth record counts for each texel.
const depthTexelBytes = 4

// texelSize returns the bytes of one texel of a resource of the given kind and format. A buffer has
// one byte for each texel, a color texture has the size of its format, and a depth texture and a depth
// record have four.
func texelSize(kind resourceKind, format uint32) uint32 {
	switch kind {
	case kindBuffer:
		return bufferBlockBytes
	case kindTexture:
		f, _ := textureFormat(format) // validateArgs accepted the format
		return uint32(f.Size())
	}
	return depthTexelBytes
}

// sizeOf returns the linear bytes of a resource of the given kind, format, and size, without padding. The
// layout of the resource reports them as the layer stride.
func sizeOf(kind resourceKind, format, width, height uint32) int64 {
	if kind == kindBuffer {
		return int64(width)
	}
	return int64(width) * int64(height) * int64(texelSize(kind, format))
}

// textureDesc returns the descriptor of the GPU texture of a color texture or a depth texture.
func (r *resource) textureDesc() gpu3d.TextureDesc {
	d := gpu3d.TextureDesc{Width: int(r.args.Width), Height: int(r.args.Height)}
	if r.kind == kindDepthTexture {
		d.Format, d.Usage = gpu3d.FormatD24S8, depthUsage(r.args.Bind)
		return d
	}
	d.Format, _ = textureFormat(r.args.Format) // validateArgs accepted the format
	d.Usage = textureUsage(r.args.Bind)
	return d
}

// charge returns the bytes that the record r counts against the total of the family. A texture with a GPU
// object counts the estimate of the device for its GPU memory, which is at least the estimate of gpu3d and so
// at least its linear size. A device can store a texel in more bytes than its format has: a depth texel of 4
// bytes can take 8. A buffer and a depth record count their linear size.
func (t *resourceTable) charge(r *resource) int64 {
	if r.kind == kindTexture || r.kind == kindDepthTexture {
		desc := r.textureDesc()
		return int64(max(t.dev.TextureMemoryBytes(desc), desc.MemoryBytes()))
	}
	return sizeOf(r.kind, r.args.Format, r.args.Width, r.args.Height)
}

// closeGPU closes the GPU objects of r and clears the references to them.
func (r *resource) closeGPU() {
	if r.buf != nil {
		r.buf.Close()
		r.buf = nil
	}
	if r.tex != nil {
		r.tex.Close()
		r.tex = nil
	}
}

// putBuffer writes data to the bytes of r. A GPU buffer that exists takes the bytes first.
func (r *resource) putBuffer(x vtest.Transfer, data []byte) error {
	if err := validateBufferBox(x, r.args.Width); err != nil {
		return err
	}
	if x.W == 0 {
		return nil
	}
	lo := int(x.X)
	hi := lo + int(x.W)
	if r.buf != nil {
		if err := r.buf.Update(lo, data); err != nil {
			return fmt.Errorf("virgl: resource %d: update buffer: %w", x.Handle, err)
		}
	}
	copy(r.data[lo:hi], data)
	return nil
}

// getBuffer returns a copy of the bytes of the box of r.
func (r *resource) getBuffer(x vtest.Transfer) ([]byte, error) {
	if err := validateBufferBox(x, r.args.Width); err != nil {
		return nil, err
	}
	lo := int(x.X)
	hi := lo + int(x.W)
	out := make([]byte, hi-lo)
	copy(out, r.data[lo:hi])
	return out, nil
}

// putTexture writes data to the rectangle of the texture of r.
func (r *resource) putTexture(x vtest.Transfer, data []byte) error {
	rect, rowLen, err := r.validateTextureBox(x)
	if err != nil {
		return err
	}
	if err := r.tex.Update(rect, data, int(rowLen)); err != nil {
		return fmt.Errorf("virgl: resource %d: update texture: %w", x.Handle, err)
	}
	return nil
}

// getTexture reads the rectangle of the texture of r.
func (r *resource) getTexture(x vtest.Transfer) ([]byte, error) {
	rect, rowLen, err := r.validateTextureBox(x)
	if err != nil {
		return nil, err
	}
	out, err := r.tex.Read(rect, int(rowLen))
	if err != nil {
		return nil, fmt.Errorf("virgl: resource %d: read texture: %w", x.Handle, err)
	}
	if uint64(len(out)) != uint64(x.Size) {
		return nil, fmt.Errorf("virgl: resource %d: device returned %d bytes, want %d", x.Handle, len(out), x.Size)
	}
	return out, nil
}

// validateTextureBox verifies the box and the size of a texture transfer. It returns the rectangle
// and the row length of the bytes.
func (r *resource) validateTextureBox(x vtest.Transfer) (image.Rectangle, uint64, error) {
	if x.Z != 0 || x.D != 1 {
		return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: texture box z %d d %d, want 0 1", x.Handle, x.Z, x.D)
	}
	if x.W == 0 || x.H == 0 {
		return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: texture box w %d h %d, want at least 1", x.Handle, x.W, x.H)
	}
	if uint64(x.X)+uint64(x.W) > uint64(r.args.Width) {
		return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: texture box x %d width %d is above %d", x.Handle, x.X, x.W, r.args.Width)
	}
	if uint64(x.Y)+uint64(x.H) > uint64(r.args.Height) {
		return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: texture box y %d height %d is above %d", x.Handle, x.Y, x.H, r.args.Height)
	}
	rowLen := uint64(x.W) * uint64(texelSize(r.kind, r.args.Format))
	if x.Stride != 0 && x.H > 1 {
		if uint64(x.Stride) < rowLen {
			return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: stride %d is below the row length %d", x.Handle, x.Stride, rowLen)
		}
		rowLen = uint64(x.Stride)
	}
	if uint64(x.Size) != rowLen*uint64(x.H) {
		return image.Rectangle{}, 0, fmt.Errorf("virgl: resource %d: texture size %d, want %d", x.Handle, x.Size, rowLen*uint64(x.H))
	}
	rect := image.Rect(int(x.X), int(x.Y), int(x.X)+int(x.W), int(x.Y)+int(x.H))
	return rect, rowLen, nil
}

// validateBufferBox verifies the box and the size of a buffer transfer of a buffer of width bytes.
func validateBufferBox(x vtest.Transfer, width uint32) error {
	if x.Y != 0 || x.Z != 0 || x.H != 1 || x.D != 1 {
		return fmt.Errorf("virgl: resource %d: buffer box y %d z %d h %d d %d, want 0 0 1 1", x.Handle, x.Y, x.Z, x.H, x.D)
	}
	if uint64(x.X)+uint64(x.W) > uint64(width) {
		return fmt.Errorf("virgl: resource %d: buffer box x %d width %d is above %d bytes", x.Handle, x.X, x.W, width)
	}
	if x.Size != x.W {
		return fmt.Errorf("virgl: resource %d: buffer size %d, want width %d", x.Handle, x.Size, x.W)
	}
	return nil
}

// validateArgs verifies the arguments of RESOURCE_CREATE. It returns the kind of the new record.
func validateArgs(a vtest.ResourceArgs) (resourceKind, error) {
	switch a.Target {
	case proto.TargetBuffer:
		if err := validateBufferArgs(a); err != nil {
			return 0, err
		}
		return kindBuffer, nil
	case proto.TargetTexture2D:
		return validateTextureArgs(a)
	}
	return 0, fmt.Errorf("virgl: resource %d: target %d is not supported", a.Handle, a.Target)
}

// validateBufferArgs verifies the arguments of a buffer.
func validateBufferArgs(a vtest.ResourceArgs) error {
	if a.Format != proto.FormatR8Unorm {
		return fmt.Errorf("virgl: resource %d: format %d is not supported for a buffer, want %d", a.Handle, a.Format, proto.FormatR8Unorm)
	}
	if a.Width < 1 || a.Width > maxBufferBytes {
		return fmt.Errorf("virgl: resource %d: buffer width %d is outside 1 to %d", a.Handle, a.Width, maxBufferBytes)
	}
	if a.Height > 1 {
		return fmt.Errorf("virgl: resource %d: buffer height %d, want 0 or 1", a.Handle, a.Height)
	}
	return validateLayers(a)
}

// validateTextureArgs verifies the arguments of a 2D texture. It returns kindTexture for a color or
// sampled format, kindDepthTexture for the depth format that the decoder backs, and kindDepth for each
// other depth format. A texture with a GPU object holds at most 256 MiB.
func validateTextureArgs(a vtest.ResourceArgs) (resourceKind, error) {
	if a.Width < 1 || a.Width > maxTextureSide {
		return 0, fmt.Errorf("virgl: resource %d: texture width %d is outside 1 to %d", a.Handle, a.Width, maxTextureSide)
	}
	if a.Height < 1 || a.Height > maxTextureSide {
		return 0, fmt.Errorf("virgl: resource %d: texture height %d is outside 1 to %d", a.Handle, a.Height, maxTextureSide)
	}
	if err := validateLayers(a); err != nil {
		return 0, err
	}
	if f, ok := textureFormat(a.Format); ok {
		if size := int64(a.Width) * int64(a.Height) * int64(f.Size()); size > maxTextureBytes {
			return 0, fmt.Errorf("virgl: resource %d: texture is %d bytes, the limit is %d", a.Handle, size, maxTextureBytes)
		}
		return kindTexture, nil
	}
	if a.Format == proto.FormatS8UintZ24Unorm {
		if size := int64(a.Width) * int64(a.Height) * depthTexelBytes; size > maxTextureBytes {
			return 0, fmt.Errorf("virgl: resource %d: texture is %d bytes, the limit is %d", a.Handle, size, maxTextureBytes)
		}
		return kindDepthTexture, nil
	}
	if isDepthFormat(a.Format) {
		return kindDepth, nil
	}
	return 0, fmt.Errorf("virgl: resource %d: format %d is not supported for a 2D texture", a.Handle, a.Format)
}

// validateLayers verifies the depth, array size, mip level, and sample count of a resource.
func validateLayers(a vtest.ResourceArgs) error {
	if a.Depth > 1 {
		return fmt.Errorf("virgl: resource %d: depth %d, want 0 or 1", a.Handle, a.Depth)
	}
	if a.ArraySize > 1 {
		return fmt.Errorf("virgl: resource %d: array size %d, want 0 or 1", a.Handle, a.ArraySize)
	}
	if a.LastLevel != 0 {
		return fmt.Errorf("virgl: resource %d: last level %d, want 0", a.Handle, a.LastLevel)
	}
	if a.Samples > 1 {
		return fmt.Errorf("virgl: resource %d: samples %d, want 0 or 1", a.Handle, a.Samples)
	}
	return nil
}

// textureUsage maps the bind flags of a texture to the usage bits of the device.
// A texture without a render target or sampler flag is sampled.
func textureUsage(bind uint32) gpu3d.Usage {
	var u gpu3d.Usage
	if bind&proto.BindRenderTarget != 0 {
		u |= gpu3d.UsageRenderTarget
	}
	if bind&proto.BindSamplerView != 0 {
		u |= gpu3d.UsageSampled
	}
	if u == 0 {
		u = gpu3d.UsageSampled
	}
	return u
}

// isDepthFormat reports whether f is a depth or stencil format. Format 20 (S8_UINT_Z24_UNORM) makes a
// depth texture, and the other formats make records without a GPU object.
func isDepthFormat(f uint32) bool {
	return f >= proto.FormatZ32Float && f <= proto.FormatZ24X8Unorm
}

// colorFormat maps a virgl color format to a gpu3d format. It returns false for any other number.
// A surface and a clear need a color format.
func colorFormat(f uint32) (gpu3d.Format, bool) {
	switch f {
	case proto.FormatB8G8R8A8Unorm:
		return gpu3d.FormatBGRA8, true
	case proto.FormatB8G8R8X8Unorm:
		return gpu3d.FormatBGRX8, true
	case proto.FormatR8G8B8A8Unorm:
		return gpu3d.FormatRGBA8, true
	case proto.FormatR8G8B8X8Unorm:
		return gpu3d.FormatRGBX8, true
	}
	return gpu3d.FormatUnknown, false
}

// depthUsage maps the bind flags of a depth texture to the usage bits of the device. Each depth texture
// can be a depth surface, so the device creates its depth view and clears it. The sampler view flag adds
// the sampled use.
func depthUsage(bind uint32) gpu3d.Usage {
	u := gpu3d.UsageDepthStencil
	if bind&proto.BindSamplerView != 0 {
		u |= gpu3d.UsageSampled
	}
	return u
}

// sampledFormat reports whether a sampler view of format f can read a texture: a sampled format or the
// depth format that the decoder backs.
func sampledFormat(f uint32) bool {
	_, ok := textureFormat(f)
	return ok || f == proto.FormatS8UintZ24Unorm
}

// textureFormat maps a virgl format of a 2D texture to a gpu3d format. It returns false for any
// other number. A texture of one of these formats can be sampled. The color formats can also be
// rendered to.
func textureFormat(f uint32) (gpu3d.Format, bool) {
	switch f {
	case proto.FormatR8Unorm:
		return gpu3d.FormatR8, true
	case proto.FormatR16G16B16A16Float:
		return gpu3d.FormatRGBA16F, true
	}
	return colorFormat(f)
}
