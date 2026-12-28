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
	"math"
	"slices"
	"strings"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Limits and word counts of the state commands. Each limit is an inclusive bound.
const (
	maxColorSurfaces = 8  // color surfaces of SET_FRAMEBUFFER_STATE
	maxSlots         = 16 // slots of the viewport and scissor states
	viewportWords    = 6  // scale x, y, z and translate x, y, z of one viewport
	scissorWords     = 2  // minx | miny<<16 and maxx | maxy<<16 of one scissor
)

// Limits of one family. Each value is an inclusive bound.
const (
	defaultMaxDecoders = 64   // open decoders of one family when the caller sets no limit, the root included
	maxFamilyPipelines = 1024 // cached pipelines of all decoders of one family
)

// anyWords is the upper bound of a wordRule that accepts any count above its lower bound.
const anyWords = -1

// wordRule is the range of word counts that an ignored command accepts.
type wordRule struct{ min, max int }

// ignoredCommands lists the commands that set state the decoder does not use.
// The decoder accepts each of them and verifies only the word count.
var ignoredCommands = map[uint8]wordRule{
	proto.CmdNop:                         {0, anyWords},
	proto.CmdSetBlendColor:               {4, 4},
	proto.CmdSetPolygonStipple:           {32, 32},
	proto.CmdSetClipState:                {32, 32},
	proto.CmdSetTessState:                {6, 6},
	proto.CmdSetFramebufferStateNoAttach: {2, 2},
	proto.CmdSetStreamoutTargets:         {1, 1},
	proto.CmdSetMinSamples:               {1, 1},
	proto.CmdSetDebugFlags:               {0, anyWords},
	proto.CmdSetTweaks:                   {2, 2},
	proto.CmdLinkShader:                  {6, 6},
}

var (
	errClosed       = errors.New("virgl: decoder is closed")
	errNotSupported = errors.New("virgl: not supported")
)

// Decoder runs the requests of one guest context on one device.
//
// Each decoder belongs to a family. NewDeviceDecoder returns the root of a new family.
// NewSibling adds a decoder for one more guest context. The decoders of a family share the device and
// the table of resources. Each decoder has its own objects, sub-contexts, bound state, and pipelines.
//
// Attachment: a decoder reaches only the resources that are attached to it, as in virtio GPU.
// CreateResource attaches the new resource to its decoder. Attach and Detach serve the import of a
// resource by another context. A command, Put, Get, and UnrefResource give the error for an unknown
// handle when the resource is not attached. UnrefResource removes the resource for the whole family.
//
// Limits: the limits of resources and of translated shaders hold for the whole family. The limits of objects,
// shader text, and pipelines hold for each decoder and for the whole family.
//
// Concurrency rule: one goroutine serves the whole family. The methods of every decoder of a family,
// and the methods of their device, must run one at a time on that goroutine. Lock the goroutine to its
// OS thread, because the Direct3D 11 device requires it. No decoder takes a lock, so two calls that
// overlap corrupt the shared table. The goroutine that calls vtest.Serve is the goroutine of the family.
type Decoder struct {
	dev       gpu3d.Device
	res       *resourceView // the resources attached to this decoder
	fam       *family       // shared by the family
	ctx       *contextTable
	v1, v2    []byte
	pipelines map[pipelineKey]pipelineEntry // cached pipelines, closed by Close
	// draws, vertices, translated shader pairs, and new pipelines of the current submit, reset by each Submit
	submitDraws, submitVerts, submitPairs, submitPipelines int
	closed                                                 bool
}

// family is the state that a root decoder shares with its siblings.
type family struct {
	table       *resourceTable             // every resource of the family
	views       map[*resourceView]struct{} // the attached resources of each open decoder
	maxDecoders int                        // limit on the open decoders
	closeDev    func()                     // closes the device after the resources, or nil when the caller owns the device
	counts      objectCounts               // objects, shaders, and shader text of all decoders
	pipelines   int                        // cached pipelines of all decoders
	pairs       pairCache                  // translated shaders of all decoders
	decoders    map[*Decoder]struct{}      // the open decoders, for the eviction of pipeline caches
}

var _ vtest.Backend = (*Decoder)(nil)

// familyLimit returns the limit on the open decoders of a family for an option value.
// The value 0 selects the default.
func familyLimit(maxDecoders int) (int, error) {
	switch {
	case maxDecoders < 0:
		return 0, fmt.Errorf("virgl: the limit on decoders is %d, want 0 or more", maxDecoders)
	case maxDecoders == 0:
		return defaultMaxDecoders, nil
	}
	return maxDecoders, nil
}

// newRoot returns the root decoder of a new family on dev. The family holds at most maxDecoders
// open decoders, and maxDecoders is at least 1. When closeDev is not nil, the last Close of the
// family calls it after the resources are closed.
func newRoot(dev gpu3d.Device, closeDev func(), maxDecoders int) *Decoder {
	v1, v2 := Caps(dev.AdapterName())
	f := &family{
		table:       newResourceTable(dev),
		views:       make(map[*resourceView]struct{}),
		decoders:    make(map[*Decoder]struct{}),
		pairs:       newPairCache(),
		maxDecoders: maxDecoders,
		closeDev:    closeDev,
	}
	return f.newMember(dev, v1, v2)
}

// newMember returns a new open decoder of the family. It has no attached resource.
func (f *family) newMember(dev gpu3d.Device, v1, v2 []byte) *Decoder {
	ctx := newContextTable()
	ctx.counts.family = &f.counts
	d := &Decoder{
		dev:       dev,
		res:       newResourceView(f),
		fam:       f,
		ctx:       ctx,
		v1:        v1,
		v2:        v2,
		pipelines: make(map[pipelineKey]pipelineEntry),
	}
	f.decoders[d] = struct{}{}
	return d
}

// NewSibling returns a decoder for one more guest context of the family of d.
// The sibling shares the device and the table of resources of the family. It has its own objects,
// sub-contexts, and pipelines, and it starts with no bound state and no attached resource.
// The family has a limit on its open decoders. NewSibling fails after Close.
func (d *Decoder) NewSibling() (*Decoder, error) {
	if d.closed {
		return nil, errClosed
	}
	if n := len(d.fam.views); n >= d.fam.maxDecoders {
		return nil, fmt.Errorf("virgl: the family has %d open decoders, the limit is %d", n, d.fam.maxDecoders)
	}
	return d.fam.newMember(d.dev, d.v1, d.v2), nil
}

// Caps returns fresh copies of the capability sets.
func (d *Decoder) Caps() (v1, v2 []byte) {
	return slices.Clone(d.v1), slices.Clone(d.v2)
}

// CreateResource adds a resource and attaches it to d. It fails after Close.
func (d *Decoder) CreateResource(r vtest.ResourceArgs) error {
	if d.closed {
		return errClosed
	}
	return d.res.create(r)
}

// UnrefResource removes a resource that is attached to d, for the whole family, and closes its GPU
// objects. A resource that is not attached to d is an unknown handle. It fails after Close.
// A worker calls it on a decoder that holds the resource. A resource that only importers hold
// stays until they detach or close.
func (d *Decoder) UnrefResource(handle uint32) error {
	if d.closed {
		return errClosed
	}
	return d.res.unref(handle)
}

// Attach attaches a resource of the family to d, as the import of the resource by another context.
// The host program calls it for an import that the sandbox allows. A guest command cannot call it.
// Attach of a resource that is already attached does nothing. A handle that names no resource gives
// the error for an unknown handle. It fails after Close.
func (d *Decoder) Attach(handle uint32) error {
	if d.closed {
		return errClosed
	}
	return d.res.attach(handle)
}

// Detach detaches a resource from d. The resource stays for the decoders that have it attached.
// The last Detach of a resource removes it, as UnrefResource does. A resource that is not attached to
// d is an unknown handle. It fails after Close.
func (d *Decoder) Detach(handle uint32) error {
	if d.closed {
		return errClosed
	}
	return d.res.detach(handle)
}

// Put writes data to a transfer. The resource must be attached to d. It fails after Close.
func (d *Decoder) Put(t vtest.Transfer, data []byte) error {
	if d.closed {
		return errClosed
	}
	return d.res.put(t, data)
}

// Get returns the bytes of a transfer. The resource must be attached to d. It fails after Close.
func (d *Decoder) Get(t vtest.Transfer) ([]byte, error) {
	if d.closed {
		return nil, errClosed
	}
	return d.res.get(t)
}

// DeviceLost returns the result of Lost of the device of the family. It returns nil while the device
// works. After the GPU removed or reset the device, it returns an error that names the reason. The
// decoders of one family share one device, so each of them gives the same result. A caller that gets an
// error must not expect the device to recover. It fails after Close.
//
// DeviceLost runs on the goroutine of the family, like every other call. See the concurrency rule of
// Decoder.
func (d *Decoder) DeviceLost() error {
	if d.closed {
		return errClosed
	}
	return d.dev.Lost()
}

// Close closes the pipelines of the decoder, gives back its share of the family limits, and detaches
// its resources. A resource that no other decoder has attached is removed. The last open decoder of a
// family also closes the device that NewDeviceDecoder made. A second call does nothing.
//
// A closed decoder keeps only its capability sets, so a caller that holds it keeps no other memory alive.
func (d *Decoder) Close() {
	if d.closed {
		return
	}
	d.closed = true
	d.closePipelines()
	d.ctx.counts.release()
	d.res.release()
	f := d.fam
	delete(f.decoders, d)
	d.dev, d.res, d.fam, d.ctx = nil, nil, nil, nil
	d.pipelines = nil
	if len(f.views) > 0 {
		return
	}
	f.table.close()
	if f.closeDev != nil {
		f.closeDev()
		f.closeDev = nil
	}
}

// Submit runs the commands of one SUBMIT_CMD message in order. It stops at the first error
// and at END_TRANSFERS. The error wraps ErrCompilerUnavailable when the shader compiler was not available.
func (d *Decoder) Submit(words []uint32) error {
	if d.closed {
		return errClosed
	}
	d.submitDraws, d.submitVerts, d.submitPairs, d.submitPipelines = 0, 0, 0, 0
	for index := 0; len(words) > 0; index++ {
		cmd, obj, args, rest, err := proto.Next(words)
		if err != nil {
			return commandError(index, uint8(words[0]), err)
		}
		done, err := d.command(cmd, obj, args)
		if err != nil {
			return commandError(index, cmd, err)
		}
		if done {
			return nil
		}
		words = rest
	}
	return nil
}

// command runs one command. It reports true for END_TRANSFERS, which ends the submit.
func (d *Decoder) command(cmd, obj uint8, args []uint32) (bool, error) {
	if cmd == proto.CmdEndTransfers {
		return true, nil
	}
	if rule, ok := ignoredCommands[cmd]; ok {
		return false, rule.verify(len(args))
	}
	return false, d.stateCommand(cmd, obj, args)
}

// stateCommand runs a command that sets the framebuffer, a viewport, a scissor, the draw state, the
// sampler slots, or an object, and it runs CLEAR, DRAW_VBO, and BLIT. Every other command is not
// supported.
func (d *Decoder) stateCommand(cmd, obj uint8, args []uint32) error {
	switch cmd {
	case proto.CmdSetFramebufferState:
		return d.setFramebuffer(args)
	case proto.CmdSetViewportState:
		return d.setViewports(args)
	case proto.CmdSetScissorState:
		return d.setScissors(args)
	case proto.CmdClear:
		return d.clearCommand(args)
	case proto.CmdSetVertexBuffers:
		return d.setVertexBuffers(args)
	case proto.CmdSetIndexBuffer:
		return d.setIndexBuffer(args)
	case proto.CmdSetConstantBuffer:
		return d.setConstantBuffer(args)
	case proto.CmdSetSampleMask:
		return d.setSampleMask(args)
	case proto.CmdSetStencilRef:
		return d.setStencilRef(args)
	case proto.CmdSetSamplerViews:
		return d.ctx.cur().setSamplerViews(args)
	case proto.CmdBindSamplerStates:
		return d.ctx.cur().bindSamplerStates(args)
	case proto.CmdDrawVBO:
		return d.drawVBO(args)
	case proto.CmdBlit:
		return d.blitCommand(args)
	case proto.CmdCreateObject, proto.CmdBindObject, proto.CmdDestroyObject, proto.CmdBindShader,
		proto.CmdCreateSubCtx, proto.CmdSetSubCtx, proto.CmdDestroySubCtx:
		return d.ctx.objectCommand(cmd, obj, args)
	}
	return errNotSupported
}

// verify returns an error when n words are outside the rule.
func (r wordRule) verify(n int) error {
	if n >= r.min && (r.max == anyWords || n <= r.max) {
		return nil
	}
	switch {
	case r.max == anyWords:
		return fmt.Errorf("virgl: got %d words, want at least %d", n, r.min)
	case r.min == r.max:
		return fmt.Errorf("virgl: got %d words, want %d", n, r.min)
	}
	return fmt.Errorf("virgl: got %d words, want %d to %d", n, r.min, r.max)
}

// contextError adds the place of a failure to an error of this package. Its text has one "virgl: " prefix,
// and Unwrap returns the error, so a caller can find ErrCompilerUnavailable in it.
type contextError struct {
	place string
	err   error
}

// Error returns the prefix, the place, and the text of the wrapped error without its prefix.
func (e *contextError) Error() string {
	return "virgl: " + e.place + ": " + strings.TrimPrefix(e.err.Error(), "virgl: ")
}

// Unwrap returns the wrapped error.
func (e *contextError) Unwrap() error { return e.err }

// commandError names the failed command and its index in the submit.
func commandError(index int, cmd uint8, err error) error {
	return &contextError{place: fmt.Sprintf("command %d %s", index, proto.CmdName(cmd)), err: err}
}

// setFramebuffer stores the depth surface and color 0. args holds the color count, the depth handle,
// and one handle for each color. Colors 1 to 7 are verified but not kept.
func (d *Decoder) setFramebuffer(args []uint32) error {
	if len(args) < 2 {
		return fmt.Errorf("virgl: got %d words, want at least 2", len(args))
	}
	count, depth := args[0], args[1]
	if count > maxColorSurfaces {
		return fmt.Errorf("virgl: %d color surfaces, the limit is %d", count, maxColorSurfaces)
	}
	if len(args) != int(count)+2 {
		return fmt.Errorf("virgl: got %d words, want %d for %d color surfaces", len(args), int(count)+2, count)
	}
	sub := d.ctx.cur()
	if err := sub.verifySurface(depth); err != nil {
		return err
	}
	colors := args[2:]
	for _, handle := range colors {
		if err := sub.verifySurface(handle); err != nil {
			return err
		}
	}
	sub.framebuffer.depth = depth
	sub.framebuffer.color = 0
	if len(colors) > 0 {
		sub.framebuffer.color = colors[0]
	}
	return nil
}

// setViewports stores viewport 0. args holds the start slot, then six floats for each viewport.
func (d *Decoder) setViewports(args []uint32) error {
	start, err := verifySlots(args, viewportWords)
	if err != nil {
		return err
	}
	vals := args[1:]
	if err := verifyFinite(vals); err != nil {
		return err
	}
	if start != 0 {
		return nil
	}
	sub := d.ctx.cur()
	for i := range sub.viewport {
		sub.viewport[i] = math.Float32frombits(vals[i])
	}
	sub.viewportSet = true
	return nil
}

// setScissors stores scissor 0. args holds the start slot, then two words for each scissor.
// The rectangle keeps its corners as they arrive, so an empty scissor stays empty.
func (d *Decoder) setScissors(args []uint32) error {
	start, err := verifySlots(args, scissorWords)
	if err != nil {
		return err
	}
	if start != 0 {
		return nil
	}
	lo, hi := args[1], args[2]
	sub := d.ctx.cur()
	sub.scissor = image.Rectangle{
		Min: image.Pt(int(lo&0xffff), int(lo>>16)),
		Max: image.Pt(int(hi&0xffff), int(hi>>16)),
	}
	sub.scissorSet = true
	return nil
}

// verifySlots verifies the words of a command that sets slots. args holds the start slot, then width
// words for each slot. It returns the start slot.
func verifySlots(args []uint32, width int) (uint32, error) {
	if len(args) < 1+width {
		return 0, fmt.Errorf("virgl: got %d words, want 1 + %d*n for n at least 1", len(args), width)
	}
	if (len(args)-1)%width != 0 {
		return 0, fmt.Errorf("virgl: got %d words, want 1 + %d*n", len(args), width)
	}
	start, n := args[0], (len(args)-1)/width
	if uint64(start)+uint64(n) > maxSlots {
		return 0, fmt.Errorf("virgl: slot %d with %d entries is above the limit of %d slots", start, n, maxSlots)
	}
	return start, nil
}

// verifyFinite returns an error for the first word that is not a finite float32.
func verifyFinite(words []uint32) error {
	for i, w := range words {
		f := float64(math.Float32frombits(w))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("virgl: value %d is not finite", i)
		}
	}
	return nil
}

// surface returns the surface object of handle. It fails for an unknown handle and for another object type.
func (c *subContext) surface(handle uint32) (surfaceObject, error) {
	v, ok := c.objects[handle]
	if !ok {
		return surfaceObject{}, fmt.Errorf("virgl: SURFACE handle %d: unknown handle", handle)
	}
	s, ok := v.(surfaceObject)
	if !ok {
		return surfaceObject{}, fmt.Errorf("virgl: SURFACE handle %d: the handle is a %s object",
			handle, proto.ObjectName(objectType(v)))
	}
	return s, nil
}

// verifySurface returns an error unless handle is 0 or a surface of the sub-context.
func (c *subContext) verifySurface(handle uint32) error {
	if handle == 0 {
		return nil
	}
	_, err := c.surface(handle)
	return err
}
