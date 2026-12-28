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

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// Limits of the commands that the device holds before the GPU runs them.
const (
	// maxEncoderDraws is the largest number of draws of one render pass. The next draw starts a new pass.
	maxEncoderDraws = 256
	// maxCommandEncoders is the largest number of encoders of one command buffer. The device commits
	// the command buffer before it starts one more.
	maxCommandEncoders = 16
	// maxCommandDraws is the largest number of draws of one command buffer. The device commits the
	// command buffer after that draw.
	maxCommandDraws = 1024
	// maxCommandBlits is the largest number of blit operations of one command buffer. The device
	// commits the command buffer after that blit so consecutive copies cannot accumulate unboundedly.
	maxCommandBlits = 1024
	// maxPendingBytes is the number of bytes of closed resources, of replaced buffers, of staging
	// buffers, and of constants at which the device commits the command buffer. The GPU frees that memory
	// when it ran the command buffer.
	maxPendingBytes = 64 << 20
	// maxInflight is the largest number of committed command buffers that the GPU did not run yet. A
	// commit past it waits for the oldest one, so the GPU memory of the commands has a bound.
	maxInflight = 3
	// maxTotalPendingBytes is the bound on pending plus in-flight retired/staging/constant bytes across
	// the current command buffer and all committed command buffers in flight.
	maxTotalPendingBytes = maxPendingBytes * (maxInflight + 1)
)

var _ gpu3d.Device = (*DeviceMetal)(nil)

// DeviceMetal is a Metal device with one command queue. It implements gpu3d.Device. Only one goroutine
// may use a DeviceMetal and its resources.
//
// # Commands
//
// The device encodes each call into the current command buffer and commits that command buffer later:
// when a texture is read, when the device closes, and at the limits of this file. The GPU runs the
// command buffers in the order of their commits, so the result of a read is the result of every call
// before it.
//
// Consecutive draws with one target and one depth target share one render pass. A pass ends when the
// next call cannot join it: a draw with another target, an update, a copy, or a read of a texture, a
// clear of one of its targets, or one of the limits.
//
// # Ownership
//
// The device owns one reference to each Objective-C object that it keeps: the device, the queue, the
// current command buffer and its open encoder, the command buffers in flight, the chunks of the
// constant ring, and the cached libraries and states. A buffer, a texture, and a pipeline own their
// Metal objects and release them in Close. A command buffer keeps the objects that it uses alive until
// the GPU ran it, so a release right after the encoding is safe, and the GPU memory of the object is
// free only after that. The device counts such memory, see maxPendingBytes.
//
// Every method that reaches Metal runs in an autorelease pool of its own.
type DeviceMetal struct {
	dev   mtlDevice
	queue mtlCommandQueue
	name  string
	open  bool
	// lost is the first error of a command buffer. Every later call returns it, and Lost does.
	lost error

	// cb is the command buffer that takes the next command, or nil when no command waits for a commit.
	cb mtlCommandBuffer
	// serial is the number of cb, or of the next command buffer when cb is nil. The first one has the
	// number 1, so 0 is no command buffer.
	serial uint64
	// done is the number of the newest command buffer that completed. The GPU runs the command buffers
	// in order, so each one up to done completed.
	done uint64
	// inflight holds the committed command buffers that are not known to be complete, the oldest first.
	inflight []inflightBuffer
	// pass is the open render pass, and blit is the open blit encoder. At most one of them is open.
	pass renderPass
	blit mtlBlitCommandEncoder
	// encoders, draws, and blits count the encoders, draws, and blit ops of cb.
	encoders, draws, blits int
	// pendingBytes counts the bytes that the GPU frees when it ran cb, see maxPendingBytes.
	// inflightBytes counts the bytes still held by committed command buffers in inflight.
	pendingBytes  int
	inflightBytes int

	ring constantRing
	// zero holds maxConstantBytes zeros. A stage without constants reads it, and so does a vertex buffer
	// slot whose buffer ends before its first element.
	zero mtlBuffer
	// blank is a texture of one transparent black texel, and blankSampler reads it. A slot that a
	// function reads and a draw leaves empty gets them, so the read is (0, 0, 0, 0) and not undefined.
	blank        *textureMetal
	blankSampler mtlSamplerState

	libraries libraryCache
	failures  failureRecord
	// samplers and depthStencils cache the states by value. Each cache holds at most maxStateCache
	// objects.
	samplers      map[samplerKey]mtlSamplerState
	depthStencils map[depthStencilKey]mtlDepthStencilState
	// copyPipelines holds the pipeline state of a texture copy with a flip or a swap, for each pixel
	// format of a destination.
	copyPipelines map[mtlPixelFormat]mtlRenderPipelineState

	// compile compiles one text. NewDeviceMetal sets compileLibrary. A test of the package replaces it
	// on one device.
	compile func(dev mtlDevice, src string) (mtlLibrary, *mtlError)
	// linkPipeline links one render pipeline with bindings reflection. A test replaces it to inject
	// compiler service failures deterministically.
	linkPipeline func(dev mtlDevice, desc *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, []mtlBinding, []mtlBinding, *mtlError)
	// linkCopy links the built-in copy pipeline. A test replaces it to inject service failures.
	linkCopy func(dev mtlDevice, desc *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, *mtlError)
	// allocShared overrides shared buffer allocation in tests to inject OOM failures.
	allocShared func(n int) (mtlBuffer, []byte, error)
	// afterWait runs after each wait for a command buffer. Only a test sets it, to make the device lose a
	// command buffer that the GPU ran.
	afterWait func()
}

// inflightBuffer is a committed command buffer with its number and retained pending byte estimate.
type inflightBuffer struct {
	cb     mtlCommandBuffer
	serial uint64
	bytes  int
}

// errDeviceClosed is the error of a call on a closed device.
var errDeviceClosed = errors.New("metal: device is closed")

// NewDeviceMetal opens the default Metal device of the system. The error wraps errors.ErrUnsupported on
// a system before macOS 14, which cannot give a draw its vertex stride.
func NewDeviceMetal() (_ *DeviceMetal, ferr error) {
	dev, err := createSystemDefaultDevice()
	if err != nil {
		return nil, err
	}
	d := &DeviceMetal{
		dev:           dev,
		name:          dev.name(),
		open:          true,
		serial:        1,
		ring:          constantRing{dev: dev},
		libraries:     newLibraryCache(),
		failures:      newFailureRecord(),
		samplers:      map[samplerKey]mtlSamplerState{},
		depthStencils: map[depthStencilKey]mtlDepthStencilState{},
		copyPipelines: map[mtlPixelFormat]mtlRenderPipelineState{},
		compile:       compileLibrary,
		linkPipeline: func(dev mtlDevice, desc *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, []mtlBinding, []mtlBinding, *mtlError) {
			return dev.newRenderPipelineStateWithBindings(desc)
		},
		linkCopy: func(dev mtlDevice, desc *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, *mtlError) {
			return dev.newRenderPipelineState(desc)
		},
	}
	defer func() {
		if ferr != nil {
			d.Close()
		}
	}()
	if !dev.supportsDynamicStride() {
		return nil, fmt.Errorf("metal: the device %q cannot set the vertex stride of a draw, which needs macOS 14: %w", d.name, errors.ErrUnsupported)
	}
	if d.queue = dev.newCommandQueue(); d.queue.id == 0 {
		return nil, errors.New("metal: cannot create a command queue")
	}
	d.zero = dev.newBufferWithLength(maxConstantBytes, mtlResourceStorageModeShared)
	if zero := d.zero.bytes(); zero == nil {
		return nil, fmt.Errorf("metal: cannot create a buffer of %d bytes", maxConstantBytes)
	} else {
		clear(zero)
	}
	if d.blankSampler = dev.newSamplerState(&mtlSamplerDescriptor{lodMaxClamp: maxLODClamp}); d.blankSampler.id == 0 {
		return nil, errors.New("metal: cannot create a sampler state")
	}
	blank, err := d.NewTexture(gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	if err != nil {
		return nil, err
	}
	d.blank = blank.(*textureMetal)
	return d, nil
}

// AdapterName returns the name of the GPU.
func (d *DeviceMetal) AdapterName() string {
	return d.name
}

// ShaderLanguage returns gpu3d.ShaderMSL: NewPipeline compiles the Metal Shading Language 2.1.
func (d *DeviceMetal) ShaderLanguage() gpu3d.ShaderLanguage {
	return gpu3d.ShaderMSL
}

// TextureMemoryBytes returns the estimate of gpu3d for a color format. A texture of gpu3d.FormatD24S8 is
// a texture of MTLPixelFormatDepth32Float_Stencil8, which stores a texel in up to 8 bytes, so the
// estimate is that of 8 bytes for each texel.
func (d *DeviceMetal) TextureMemoryBytes(desc gpu3d.TextureDesc) int {
	if desc.Format.Depth() {
		return max(2*gpu3d.TiledBytes(desc.Width, desc.Height, gpu3d.FormatD24S8), gpu3d.MinResourceBytes)
	}
	return desc.MemoryBytes()
}

// RequiresVertexBoundsCheck returns true. Metal does not define the read of a vertex element outside
// its buffer, so the caller keeps each vertex and each instance of a draw inside its vertex buffer.
func (d *DeviceMetal) RequiresVertexBoundsCheck() bool {
	return true
}

// Lost returns nil while the device works. After a command buffer failed, it returns the error of the
// first one that did, and every other call of the device and of its resources returns the same error. A
// closed device has no error, so Lost returns nil after Close.
func (d *DeviceMetal) Lost() error {
	if !d.open {
		return nil
	}
	if d.lost == nil {
		d.reap()
	}
	return d.lost
}

// ready returns an error when the device is closed or lost. It first asks each command buffer in flight
// for its state, so the device learns of a failure at the next call and not at the next read.
func (d *DeviceMetal) ready() error {
	if !d.open {
		return errDeviceClosed
	}
	if d.lost == nil {
		d.reap()
	}
	return d.lost
}

// do runs fn in an autorelease pool and returns its error.
func (d *DeviceMetal) do(fn func() error) (err error) {
	withAutoreleasePool(func() { err = fn() })
	return err
}

// fail records the error e of a command buffer, or of the device itself, as the reason of the loss. The
// first reason stays. The text of the error is valid UTF-8 without control characters, and it has at
// most maxErrorBytes.
func (d *DeviceMetal) fail(e *mtlError) {
	if d.lost != nil {
		return
	}
	text := "a command buffer failed without an error"
	if e != nil {
		text = e.Error()
	}
	d.lost = errors.New(limitText("metal: the device is lost: " + text))
}

// inUse reports whether a command buffer that did not complete can read or write a resource. The
// argument is the number of the last command buffer that uses the resource, or 0 for none.
func (d *DeviceMetal) inUse(serial uint64) bool {
	return serial > d.done
}

// reap releases the command buffers in flight that completed, the oldest first. It does not wait.
func (d *DeviceMetal) reap() {
	for len(d.inflight) > 0 {
		switch d.inflight[0].cb.status() {
		case mtlCommandBufferStatusCompleted:
		case mtlCommandBufferStatusError:
			d.fail(d.inflight[0].cb.err())
		default:
			return
		}
		d.retire()
	}
}

// retire releases the oldest command buffer in flight, which completed or failed, and frees the
// constants that only it and the ones before it read.
func (d *DeviceMetal) retire() {
	f := d.inflight[0]
	f.cb.release()
	n := copy(d.inflight, d.inflight[1:])
	d.inflight[n] = inflightBuffer{}
	d.inflight = d.inflight[:n]
	d.inflightBytes -= f.bytes
	if d.inflightBytes < 0 {
		d.inflightBytes = 0
	}
	d.done = f.serial
	d.ring.reclaim(d.done)
}

// waitOldest waits until the GPU ran the oldest command buffer in flight, and retires it.
func (d *DeviceMetal) waitOldest() {
	cb := d.inflight[0].cb
	cb.waitUntilCompleted()
	if cb.status() != mtlCommandBufferStatusCompleted {
		d.fail(cb.err())
	}
	if d.afterWait != nil {
		d.afterWait()
	}
	d.retire()
}

// commands returns the command buffer that takes the next command. It makes one when none is open.
func (d *DeviceMetal) commands() (mtlCommandBuffer, error) {
	if d.cb.id == 0 {
		if d.cb = d.queue.commandBuffer(); d.cb.id == 0 {
			d.fail(packageError("the command queue returned no command buffer"))
			return mtlCommandBuffer{}, d.lost
		}
	}
	return d.cb, nil
}

// endEncoding ends the open render pass or the open blit encoder, if there is one.
func (d *DeviceMetal) endEncoding() {
	if d.pass.enc.id != 0 {
		d.pass.enc.endEncoding()
		d.pass.enc.release()
		d.pass = renderPass{}
	}
	if d.blit.id != 0 {
		d.blit.endEncoding()
		d.blit.release()
		d.blit = mtlBlitCommandEncoder{}
	}
}

// flush ends the open encoder and commits the current command buffer. Then it waits for the oldest
// command buffers while more than maxInflight are in flight or total in-flight bytes exceed
// maxTotalPendingBytes. A lost device commits nothing.
func (d *DeviceMetal) flush() {
	d.endEncoding()
	pending := d.pendingBytes
	d.pendingBytes = 0
	if d.cb.id == 0 {
		return
	}
	if d.lost != nil {
		d.cb.release()
	} else {
		d.cb.commit()
		d.inflight = append(d.inflight, inflightBuffer{cb: d.cb, serial: d.serial, bytes: pending})
		d.inflightBytes += pending
	}
	d.cb = mtlCommandBuffer{}
	d.serial++
	d.encoders, d.draws, d.blits = 0, 0, 0
	for len(d.inflight) > maxInflight || (len(d.inflight) > 0 && d.inflightBytes > maxTotalPendingBytes) {
		d.waitOldest()
	}
}

// waitUntilDone waits until the command buffer numbered serial has completed. If serial is the open
// command buffer, it commits that command buffer first.
func (d *DeviceMetal) waitUntilDone(serial uint64) error {
	if !d.inUse(serial) {
		return d.lost
	}
	if d.cb.id != 0 && serial == d.serial {
		d.flush()
	}
	for len(d.inflight) > 0 && d.inUse(serial) {
		d.waitOldest()
	}
	return d.lost
}

// finish commits the current command buffer and waits until the GPU ran every command. It returns the
// error of a lost device, so the caller does not read what a failed command buffer left.
func (d *DeviceMetal) finish() error {
	d.flush()
	for len(d.inflight) > 0 {
		d.waitOldest()
	}
	return d.lost
}

// settle commits the current command buffer when it reached a limit. A method calls it when its own
// commands are complete, so a commit never splits them.
func (d *DeviceMetal) settle() {
	if d.pendingBytes >= maxPendingBytes || d.draws >= maxCommandDraws || d.blits >= maxCommandBlits ||
		d.inflightBytes+d.pendingBytes > maxTotalPendingBytes {
		d.flush()
	}
}

// reserveEncoder ends the open encoder and makes room for one more encoder in the current command
// buffer. It commits a command buffer that has maxCommandEncoders, and returns the one for the encoder.
func (d *DeviceMetal) reserveEncoder() (mtlCommandBuffer, error) {
	d.endEncoding()
	if d.encoders >= maxCommandEncoders {
		d.flush()
		if d.lost != nil {
			return mtlCommandBuffer{}, d.lost
		}
	}
	cb, err := d.commands()
	if err != nil {
		return mtlCommandBuffer{}, err
	}
	d.encoders++
	return cb, nil
}

// blitEncoder returns the open blit encoder. It ends an open render pass and starts a blit encoder
// when none is open, so consecutive copies share one encoder.
func (d *DeviceMetal) blitEncoder() (mtlBlitCommandEncoder, error) {
	if d.blit.id != 0 {
		return d.blit, nil
	}
	cb, err := d.reserveEncoder()
	if err != nil {
		return mtlBlitCommandEncoder{}, err
	}
	if d.blit = cb.blitCommandEncoder(); d.blit.id == 0 {
		d.fail(packageError("the command buffer returned no blit encoder"))
		return mtlBlitCommandEncoder{}, d.lost
	}
	return d.blit, nil
}

// releaseStates releases the objects of a state cache and empties it.
func releaseStates[K comparable, V interface{ release() }](cache map[K]V) {
	for _, state := range cache {
		state.release()
	}
	clear(cache)
}

// Close commits the commands that wait, waits until the GPU ran every command, and releases the caches,
// the queue, and the device. A buffer, a texture, or a pipeline of the device that is still open stays
// valid for its own Close only. A second call does nothing.
func (d *DeviceMetal) Close() {
	if !d.open {
		return
	}
	withAutoreleasePool(func() {
		_ = d.finish()
		if d.blank != nil {
			d.blank.Close()
			d.blank = nil
		}
		d.ring.release()
		d.libraries.reset()
		d.failures.reset()
		releaseStates(d.samplers)
		releaseStates(d.depthStencils)
		releaseStates(d.copyPipelines)
		for _, id := range []*objc.ID{&d.blankSampler.id, &d.zero.id, &d.queue.id, &d.dev.id} {
			release(*id)
			*id = 0
		}
	})
	d.open = false
	d.lost = nil
}
