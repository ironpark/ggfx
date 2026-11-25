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

	"github.com/ironpark/ggfx/internal/gpu3d"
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

// anyWords is the upper bound of a wordRule that accepts any count above its lower bound.
const anyWords = -1

// wordRule is the range of word counts that an ignored command accepts.
type wordRule struct{ min, max int }

// ignoredCommands lists the commands that set state this milestone does not use.
// The decoder accepts each of them and verifies only the word count.
var ignoredCommands = map[uint8]wordRule{
	proto.CmdNop:                         {0, anyWords},
	proto.CmdSetSamplerViews:             {2, anyWords},
	proto.CmdSetStencilRef:               {1, 1},
	proto.CmdSetBlendColor:               {4, 4},
	proto.CmdBindSamplerStates:           {2, anyWords},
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

// Decoder runs the requests of one connection on one device. Only the goroutine that calls
// vtest.Serve may use it. Close does not close the device.
type Decoder struct {
	dev       gpu3d.Device
	res       *resourceTable
	ctx       *contextTable
	v1, v2    []byte
	pipelines map[pipelineKey]pipelineEntry // cached pipelines, closed by Close
	// draws and vertices of the current submit, reset by each Submit
	submitDraws, submitVerts int
	closed                   bool
}

var _ vtest.Backend = (*Decoder)(nil)

// NewDecoder returns a decoder for one connection on dev. The capability sets come from the adapter name.
func NewDecoder(dev gpu3d.Device) *Decoder {
	v1, v2 := Caps(dev.AdapterName())
	return &Decoder{
		dev:       dev,
		res:       newResourceTable(dev),
		ctx:       newContextTable(),
		v1:        v1,
		v2:        v2,
		pipelines: make(map[pipelineKey]pipelineEntry),
	}
}

// Caps returns fresh copies of the capability sets.
func (d *Decoder) Caps() (v1, v2 []byte) {
	return slices.Clone(d.v1), slices.Clone(d.v2)
}

// CreateResource adds a resource. It fails after Close.
func (d *Decoder) CreateResource(r vtest.ResourceArgs) error {
	if d.closed {
		return errClosed
	}
	return d.res.create(r)
}

// UnrefResource removes a resource and closes its GPU objects. It fails after Close.
func (d *Decoder) UnrefResource(handle uint32) error {
	if d.closed {
		return errClosed
	}
	return d.res.unref(handle)
}

// Put writes data to a transfer. It fails after Close.
func (d *Decoder) Put(t vtest.Transfer, data []byte) error {
	if d.closed {
		return errClosed
	}
	return d.res.put(t, data)
}

// Get returns the bytes of a transfer. It fails after Close.
func (d *Decoder) Get(t vtest.Transfer) ([]byte, error) {
	if d.closed {
		return nil, errClosed
	}
	return d.res.get(t)
}

// Close closes the pipelines and then the resources of the connection. A second call does nothing.
func (d *Decoder) Close() {
	if d.closed {
		return
	}
	d.closed = true
	d.closePipelines()
	d.res.close()
}

// Submit runs the commands of one SUBMIT_CMD message in order. It stops at the first error
// and at END_TRANSFERS.
func (d *Decoder) Submit(words []uint32) error {
	if d.closed {
		return errClosed
	}
	d.submitDraws, d.submitVerts = 0, 0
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

// stateCommand runs a command that sets the framebuffer, a viewport, a scissor, the draw state, or an
// object. Every other command is not supported.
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
	case proto.CmdDrawVBO:
		return d.drawVBO(args)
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

// commandError names the failed command and its index in the submit. The result keeps one "virgl: " prefix.
func commandError(index int, cmd uint8, err error) error {
	msg := strings.TrimPrefix(err.Error(), "virgl: ")
	return fmt.Errorf("virgl: command %d %s: %s", index, proto.CmdName(cmd), msg)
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
