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
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Paths of the texture recordings. The probe ran with the capsets of virgl_test_server, so Mesa sends
// the fields that the capsets of this decoder hide. The texture scene ran with Caps("ggfx").
const (
	limitedProbe   = "testdata/limited/probe.stream"
	limitedTexture = "testdata/limited/texture.stream"
)

// Words of the texture recordings.
const (
	identitySwizzleWord = 0x688   // swizzle word of a view that keeps r, g, b, and a
	nearestRepeatS0     = 0x31000 // S0 of GL_NEAREST with GL_REPEAT: probe step 0
	linearClampS0       = 0x33212 // S0 of GL_LINEAR with GL_CLAMP_TO_EDGE: texture scene, row 0
)

// baseState is the SAMPLER_STATE of probe step 0: nearest filters without mipmaps, REPEAT, compare
// function 3, and the LOD range 0 to 1000.
var baseState = samplerStateObject{mipFilter: 2, compareFunc: 3, maxLOD: 1000}

// baseView is the SAMPLER_VIEW of probe step 0: the RGBA8 resource 3 with levels 0 to 2.
var baseView = samplerViewObject{
	resource: 3, format: proto.FormatR8G8B8A8Unorm, target: 2, lastLevel: 2, swizzle: tgsi.IdentitySwizzle,
}

// texFS samples unit 0 at its varying, as the fragment shader of the texture scene does.
const texFS = `FRAG
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
  0: TEX OUT[0], IN[0].xyyy, SAMP[0], 2D
  1: END
`

// texVS is drawVS with a varying that it samples from unit 0 at IN[1].
const texVS = `VERT
DCL IN[0]
DCL IN[1]
DCL CONST[0]
DCL OUT[0], POSITION
DCL OUT[1], GENERIC[0]
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
IMM[0] FLT32 {0, 1, 0, 0}
  0: ADD OUT[0].xy, IN[0].xyxx, CONST[0].xyxx
  1: MOV OUT[0].z, IMM[0].xxxx
  2: MOV OUT[0].w, IMM[0].yyyy
  3: TEX OUT[1], IN[1].xyyy, SAMP[0], 2D
  4: END
`

// unit16FS samples unit 16, which is above the last slot.
const unit16FS = `FRAG
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[16]
DCL SVIEW[16], 2D, FLOAT
  0: TEX OUT[0], IN[0].xyyy, SAMP[16], 2D
  1: END
`

// recordedCommand is one command of a SUBMIT_CMD message.
type recordedCommand struct {
	cmd, obj uint8
	args     []uint32
}

// probeSteps returns the commands of each step of a recording. A step starts with a CLEAR whose red
// value is step/256. The commands before the first CLEAR belong to step -1.
func probeSteps(t *testing.T, path string) map[int][]recordedCommand {
	t.Helper()
	steps := map[int][]recordedCommand{}
	step := -1
	for _, words := range submitWords(t, path) {
		for len(words) > 0 {
			cmd, obj, args, rest, err := proto.Next(words)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if cmd == proto.CmdClear {
				step = int(math.Round(float64(math.Float32frombits(args[1])) * 256))
			}
			steps[step] = append(steps[step], recordedCommand{cmd: cmd, obj: obj, args: args})
			words = rest
		}
	}
	return steps
}

// createdAt returns the words of the only CREATE_OBJECT of type obj in a step.
func createdAt(t *testing.T, steps map[int][]recordedCommand, step int, obj uint8) []uint32 {
	t.Helper()
	var found [][]uint32
	for _, c := range steps[step] {
		if c.cmd == proto.CmdCreateObject && c.obj == obj {
			found = append(found, c.args)
		}
	}
	if len(found) != 1 {
		t.Fatalf("step %d creates %d %s objects, want 1", step, len(found), proto.ObjectName(obj))
	}
	return found[0]
}

// samplerViewCmd returns CREATE_OBJECT of a SAMPLER_VIEW of level 0 and layer 0 with the target bits 0,
// as Mesa sends it with the capsets of this decoder.
func samplerViewCmd(handle, resource, format, swizzle uint32) []uint32 {
	return viewWordsCmd(handle, resource, format, 0, 0, swizzle)
}

// viewWordsCmd returns CREATE_OBJECT of a SAMPLER_VIEW with each word after the handle.
func viewWordsCmd(handle, resource, formatTarget, layers, levels, swizzle uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectSamplerView, handle, resource, formatTarget, layers, levels, swizzle)
}

// samplerStateCmd returns CREATE_OBJECT of a SAMPLER_STATE with S0, the LOD bias, the LOD range 0 to
// 1000, and a zero border color.
func samplerStateCmd(handle, s0 uint32, bias float32) []uint32 {
	return stateWordsCmd(handle, s0, append(floatWords(bias, 0, 1000), 0, 0, 0, 0)...)
}

// stateWordsCmd returns CREATE_OBJECT of a SAMPLER_STATE with S0 and the eight words after it.
func stateWordsCmd(handle, s0 uint32, rest ...uint32) []uint32 {
	return cmdWords(proto.CmdCreateObject, proto.ObjectSamplerState, append([]uint32{handle, s0}, rest...)...)
}

// setViewsCmd returns SET_SAMPLER_VIEWS of the stage from the start slot.
func setViewsCmd(stage, start uint32, handles ...uint32) []uint32 {
	return cmdWords(proto.CmdSetSamplerViews, 0, append([]uint32{stage, start}, handles...)...)
}

// bindSamplersCmd returns BIND_SAMPLER_STATES of the stage from the start slot.
func bindSamplersCmd(stage, start uint32, handles ...uint32) []uint32 {
	return cmdWords(proto.CmdBindSamplerStates, 0, append([]uint32{stage, start}, handles...)...)
}

// TestSamplerFieldPositions decodes the sampler states and the sampler views of the probe. Each step
// changes one value from step 0, so each decoded object differs from step 0 in that one field.
func TestSamplerFieldPositions(t *testing.T) {
	steps := probeSteps(t, limitedProbe)
	states := []struct {
		step int
		edit func(*samplerStateObject)
	}{
		{0, func(*samplerStateObject) {}},
		{1, func(s *samplerStateObject) { s.wrapS = 2 }},
		{2, func(s *samplerStateObject) { s.wrapT = 2 }},
		{3, func(s *samplerStateObject) { s.wrapR = 2 }},
		{4, func(s *samplerStateObject) { s.wrapS = 4 }},
		{5, func(s *samplerStateObject) { s.wrapS = 3 }},
		{6, func(s *samplerStateObject) { s.magFilter = 1 }},
		{7, func(s *samplerStateObject) { s.minFilter = 1 }},
		{8, func(s *samplerStateObject) { s.mipFilter = 0 }},
		{9, func(s *samplerStateObject) { s.mipFilter = 1 }},
		{10, func(s *samplerStateObject) { s.lodBias = 1.5 }},
		{11, func(s *samplerStateObject) { s.minLOD = 0.5 }},
		{12, func(s *samplerStateObject) { s.maxLOD = 2.5 }},
		{13, func(s *samplerStateObject) { s.wrapS, s.border = 3, [4]float32{0.25, 0.5, 0.75, 1} }},
		{29, func(s *samplerStateObject) { s.compare = true }},
		{30, func(s *samplerStateObject) { s.compare, s.compareFunc = true, 4 }},
	}
	for _, tt := range states {
		want := baseState
		tt.edit(&want)
		if got := decodeSamplerState(createdAt(t, steps, tt.step, proto.ObjectSamplerState)); got != want {
			t.Errorf("step %d: sampler state %+v, want %+v", tt.step, got, want)
		}
	}
	views := []struct {
		step int
		edit func(*samplerViewObject)
	}{
		{0, func(*samplerViewObject) {}},
		{14, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{1, 1, 2, 3} }},
		{15, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{0, 2, 2, 3} }},
		{16, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{0, 1, 3, 3} }},
		{17, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{0, 1, 2, 0} }},
		{18, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{tgsi.SwizzleZero, 1, 2, 3} }},
		{19, func(v *samplerViewObject) { v.swizzle = tgsi.Swizzle{tgsi.SwizzleOne, 1, 2, 3} }},
		{20, func(v *samplerViewObject) { v.firstLevel = 1 }},
		{21, func(v *samplerViewObject) { v.lastLevel = 1 }},
		{22, func(v *samplerViewObject) { v.resource = 4 }},
		{23, func(v *samplerViewObject) { v.resource, v.format = 5, proto.FormatR16G16B16A16Float }},
		{24, func(v *samplerViewObject) { v.format = 104 }},
		{25, func(v *samplerViewObject) { v.target = 7 }},
		{26, func(v *samplerViewObject) { v.resource, v.target, v.lastLayer, v.lastLevel = 6, 7, 3, 0 }},
		{27, func(v *samplerViewObject) {
			v.resource, v.target, v.firstLayer, v.lastLayer, v.lastLevel = 6, 7, 1, 2, 0
		}},
		{28, func(v *samplerViewObject) {
			v.resource, v.format, v.lastLevel, v.swizzle = 7, proto.FormatZ24X8Unorm, 0, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}
		}},
		{31, func(*samplerViewObject) {}},
		{36, func(v *samplerViewObject) {
			v.resource, v.format, v.lastLevel = 8, proto.FormatR8Unorm, 0
			v.swizzle = tgsi.Swizzle{0, tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleOne}
		}},
	}
	for _, tt := range views {
		want := baseView
		tt.edit(&want)
		if got := decodeSamplerView(createdAt(t, steps, tt.step, proto.ObjectSamplerView)); got != want {
			t.Errorf("step %d: sampler view %+v, want %+v", tt.step, got, want)
		}
	}
}

// TestSamplerTextureSceneViews decodes the views of the texture scene. With the capsets of this
// decoder, Mesa sends the target bits 0 and level 0 for a 2D texture without mipmaps.
func TestSamplerTextureSceneViews(t *testing.T) {
	want := map[uint32]samplerViewObject{
		7:    {resource: 2, format: proto.FormatR8G8B8A8Unorm, swizzle: tgsi.IdentitySwizzle},
		0xf:  {resource: 3, format: proto.FormatR8G8B8X8Unorm, swizzle: tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}},
		0x10: {resource: 4, format: proto.FormatR8G8B8A8Unorm, swizzle: tgsi.Swizzle{tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleZero, 3}},
		0x11: {resource: 5, format: proto.FormatR16G16B16A16Float, swizzle: tgsi.IdentitySwizzle},
	}
	got := map[uint32]samplerViewObject{}
	for _, c := range probeSteps(t, limitedTexture)[0] {
		if c.cmd == proto.CmdCreateObject && c.obj == proto.ObjectSamplerView {
			got[c.args[0]] = decodeSamplerView(c.args)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("the texture scene creates %d views, want %d", len(got), len(want))
	}
	for h, w := range want {
		if got[h] != w {
			t.Errorf("view %d: %+v, want %+v", h, got[h], w)
		}
	}
}

// TestSamplerRecordedObjects creates each sampler state and each sampler view of both recordings. The
// views of a target other than 2D or of a format that no texture samples are refused at creation.
// The other objects are stored.
func TestSamplerRecordedObjects(t *testing.T) {
	refused := map[int]string{
		24: "SAMPLER_VIEW handle 43: format 104 is not a sampled format",
		25: "SAMPLER_VIEW handle 44: target 7 is not supported, only 2D",
		26: "SAMPLER_VIEW handle 45: target 7 is not supported, only 2D",
		27: "SAMPLER_VIEW handle 46: target 7 is not supported, only 2D",
		28: "SAMPLER_VIEW handle 47: format 21 is not a sampled format",
	}
	for _, path := range []string{limitedProbe, limitedTexture} {
		tbl := newContextTable()
		steps := probeSteps(t, path)
		for step, cmds := range steps {
			for _, c := range cmds {
				if c.cmd != proto.CmdCreateObject || (c.obj != proto.ObjectSamplerView && c.obj != proto.ObjectSamplerState) {
					continue
				}
				err := createCmd(tbl, c.obj, c.args)
				if want, ok := refused[step]; ok && path == limitedProbe && c.obj == proto.ObjectSamplerView {
					wantError(t, err, want)
					continue
				}
				if err != nil {
					t.Errorf("%s step %d: %v", path, step, err)
				}
			}
		}
	}
}

// TestSamplerObjectRefusals creates objects with a value that no draw supports. Each one is refused
// with a reason and not stored, and the same handle then takes a valid object.
func TestSamplerObjectRefusals(t *testing.T) {
	inf := math.Float32bits(float32(math.Inf(1)))
	nan := math.Float32bits(float32(math.NaN()))
	rgba := uint32(proto.FormatR8G8B8A8Unorm)
	cases := []struct {
		name string
		cmd  []uint32
		want string
	}{
		{"view target 7", viewWordsCmd(5, 3, rgba|7<<24, 0, 0, identitySwizzleWord), "target 7 is not supported, only 2D"},
		{"view target 1", viewWordsCmd(5, 3, rgba|1<<24, 0, 0, identitySwizzleWord), "target 1 is not supported, only 2D"},
		{"view format 0", samplerViewCmd(5, 3, 0, identitySwizzleWord), "format 0 is not a sampled format"},
		{"view format 28", samplerViewCmd(5, 3, proto.FormatR32Float, identitySwizzleWord), "format 28 is not a sampled format"},
		{"view swizzle r 6", samplerViewCmd(5, 3, rgba, identitySwizzleWord&^7|6), "swizzle component 0 is 6, the limit is 5"},
		{"view swizzle a 7", samplerViewCmd(5, 3, rgba, identitySwizzleWord|7<<9), "swizzle component 3 is 7, the limit is 5"},
		{"view 5 words", cmdWords(proto.CmdCreateObject, proto.ObjectSamplerView, 5, 3, rgba, 0, 0), "got 5 words, want 6"},
		{"wrap s 1", samplerStateCmd(5, nearestRepeatS0|1, 0), "wrap s is 1, want 0, 2, 3, or 4"},
		{"wrap t 5", samplerStateCmd(5, nearestRepeatS0|5<<3, 0), "wrap t is 5, want 0, 2, 3, or 4"},
		{"wrap r 7", samplerStateCmd(5, nearestRepeatS0|7<<6, 0), "wrap r is 7, want 0, 2, 3, or 4"},
		{"min filter 2", samplerStateCmd(5, nearestRepeatS0|2<<9, 0), "min filter 2, want 0 or 1"},
		{"mip filter 3", samplerStateCmd(5, nearestRepeatS0|3<<11, 0), "mip filter 3, want 0, 1, or 2"},
		{"mag filter 3", samplerStateCmd(5, nearestRepeatS0|3<<13, 0), "mag filter 3, want 0 or 1"},
		{"LOD bias NaN", stateWordsCmd(5, nearestRepeatS0, nan, 0, 0, 0, 0, 0, 0), "LOD bias is not finite"},
		{"min LOD infinite", stateWordsCmd(5, nearestRepeatS0, 0, inf, inf, 0, 0, 0, 0), "min LOD is not finite"},
		{"max LOD NaN", stateWordsCmd(5, nearestRepeatS0, 0, 0, nan, 0, 0, 0, 0), "max LOD is not finite"},
		{"border NaN", stateWordsCmd(5, nearestRepeatS0, 0, 0, 0, 0, 0, nan, 0), "border color is not finite"},
		{"min LOD above max LOD", stateWordsCmd(5, nearestRepeatS0, append(floatWords(0, 2, 1), 0, 0, 0, 0)...), "min LOD 2 is above max LOD 1"},
		{"state 8 words", stateWordsCmd(5, nearestRepeatS0, 0, 0, 0, 0, 0, 0), "got 8 words, want 9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newFakeDecoder(t)
			wantCommandErr(t, dec.Submit(c.cmd), 0, "CREATE_OBJECT", c.want)
			if _, ok := dec.ctx.cur().objects[5]; ok {
				t.Fatal("the refused object is stored")
			}
			mustSubmit(t, dec, flat(samplerViewCmd(5, 3, rgba, identitySwizzleWord), samplerStateCmd(6, nearestRepeatS0, 0)))
		})
	}
}

// slotState is the view and sampler slots of the vertex and the fragment stage.
type slotState struct{ views, samplers [2][maxSamplerSlots]uint32 }

// slotsOf returns the slots of the current sub-context of dec.
func slotsOf(dec *Decoder) slotState {
	sub := dec.ctx.cur()
	return slotState{views: sub.views, samplers: sub.samplers}
}

// TestSamplerRecordedSlots sends the slot commands of probe steps 31, 33, and 34. Step 31 binds the
// vertex stage, step 33 binds two slots, and step 34 starts at slot 1.
func TestSamplerRecordedSlots(t *testing.T) {
	steps := probeSteps(t, limitedProbe)
	dec, _ := newFakeDecoder(t)
	rgba := uint32(proto.FormatR8G8B8A8Unorm)
	mustSubmit(t, dec, flat(
		samplerViewCmd(0x29, 4, rgba, identitySwizzleWord),
		samplerViewCmd(0x32, 3, rgba, identitySwizzleWord),
		samplerStateCmd(0x10, nearestRepeatS0, 0)))
	var want slotState
	edits := map[int]func(){
		31: func() { want.views[0][0], want.samplers[0][0] = 0x32, 0x10 },
		33: func() {
			want.views[1][0], want.views[1][1] = 0x29, 0x32
			want.samplers[1][0], want.samplers[1][1] = 0x10, 0x10
		},
		34: func() { want.views[1][1] = 0x29 },
	}
	for _, step := range []int{31, 33, 34} {
		for _, c := range steps[step] {
			if c.cmd == proto.CmdSetSamplerViews || c.cmd == proto.CmdBindSamplerStates {
				mustSubmit(t, dec, cmdWords(c.cmd, 0, c.args...))
			}
		}
		edits[step]()
		if got := slotsOf(dec); got != want {
			t.Fatalf("after step %d: slots %+v, want %+v", step, got, want)
		}
	}
}

// TestSamplerSlotCommands sends SET_SAMPLER_VIEWS and BIND_SAMPLER_STATES with good and bad words. A
// refused command changes no slot, and the next command runs.
func TestSamplerSlotCommands(t *testing.T) {
	cases := []struct {
		name string
		cmd  []uint32
		want string // text of the error, or "" for success
		edit func(*slotState)
	}{
		{"views of the fragment stage", setViewsCmd(1, 0, 9, 0, 9), "", func(s *slotState) { s.views[1][0], s.views[1][2] = 9, 9 }},
		{"views from slot 14", setViewsCmd(0, 14, 9, 9), "", func(s *slotState) { s.views[0][14], s.views[0][15] = 9, 9 }},
		{"views without handles", setViewsCmd(1, 3), "", nil},
		{"views of the geometry stage with zeros", setViewsCmd(2, 0, 0, 0), "", nil},
		{"views of stage 5 with zeros", setViewsCmd(5, 15, 0), "", nil},
		{"view 1 word", cmdWords(proto.CmdSetSamplerViews, 0, 1), "got 1 words, want at least 2", nil},
		{"views of stage 6", setViewsCmd(6, 0), "stage 6 is not in 0 to 5", nil},
		{"view of the geometry stage", setViewsCmd(2, 0, 9), "stage 2 takes no SAMPLER_VIEW objects", nil},
		{"view slot 16", setViewsCmd(1, 16, 9), "slot 16 with 1 entries is above the limit of 16 slots", nil},
		{"views past slot 15", setViewsCmd(1, 15, 9, 9), "slot 15 with 2 entries is above the limit of 16 slots", nil},
		{"17 views", setViewsCmd(1, 0, make([]uint32, 17)...), "slot 0 with 17 entries is above the limit of 16 slots", nil},
		{"start at 32 bits", setViewsCmd(1, 0xffffffff, 9), "slot 4294967295 with 1 entries", nil},
		{"unknown view", setViewsCmd(1, 0, 9, 11), "SAMPLER_VIEW handle 11: unknown handle", nil},
		{"state as view", setViewsCmd(1, 0, 9, 10), "SAMPLER_VIEW handle 10: the handle is a SAMPLER_STATE object", nil},
		{"samplers of the fragment stage", bindSamplersCmd(1, 0, 10, 0, 10), "", func(s *slotState) { s.samplers[1][0], s.samplers[1][2] = 10, 10 }},
		{"samplers of the vertex stage", bindSamplersCmd(0, 0, 10), "", func(s *slotState) { s.samplers[0][0] = 10 }},
		{"16 samplers", bindSamplersCmd(1, 0, make([]uint32, 16)...), "", nil},
		{"sampler 1 word", cmdWords(proto.CmdBindSamplerStates, 0, 1), "got 1 words, want at least 2", nil},
		{"sampler start 1", bindSamplersCmd(1, 1, 10), "start slot 1, want 0", nil},
		{"17 samplers", bindSamplersCmd(1, 0, make([]uint32, 17)...), "slot 0 with 17 entries is above the limit of 16 slots", nil},
		{"sampler of the compute stage", bindSamplersCmd(5, 0, 10), "stage 5 takes no SAMPLER_STATE objects", nil},
		{"unknown sampler", bindSamplersCmd(1, 0, 12), "SAMPLER_STATE handle 12: unknown handle", nil},
		{"view as sampler", bindSamplersCmd(1, 0, 10, 9), "SAMPLER_STATE handle 9: the handle is a SAMPLER_VIEW object", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newFakeDecoder(t)
			mustSubmit(t, dec, flat(
				samplerViewCmd(9, 3, proto.FormatR8G8B8A8Unorm, identitySwizzleWord),
				samplerStateCmd(10, nearestRepeatS0, 0)))
			var want slotState
			err := dec.Submit(c.cmd)
			name := proto.CmdName(uint8(c.cmd[0]))
			if c.want != "" {
				wantCommandErr(t, err, 0, name, c.want)
			} else if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if c.edit != nil {
				c.edit(&want)
			}
			if got := slotsOf(dec); got != want {
				t.Fatalf("slots %+v, want %+v", got, want)
			}
			mustSubmit(t, dec, flat(setViewsCmd(1, 0, 9), bindSamplersCmd(1, 0, 10)))
			wantCalls(t, dev)
		})
	}
}

// TestSamplerSlotsUnbind verifies that handle 0 empties a slot and that DESTROY_OBJECT empties each
// slot of the object. Each sub-context has its own slots.
func TestSamplerSlotsUnbind(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	mustSubmit(t, dec, flat(
		samplerViewCmd(9, 3, proto.FormatR8G8B8A8Unorm, identitySwizzleWord),
		samplerStateCmd(10, nearestRepeatS0, 0),
		setViewsCmd(0, 0, 9, 9), setViewsCmd(1, 4, 9),
		bindSamplersCmd(0, 0, 10), bindSamplersCmd(1, 0, 10, 10)))
	var want slotState
	want.views[0][0], want.views[0][1], want.views[1][4] = 9, 9, 9
	want.samplers[0][0], want.samplers[1][0], want.samplers[1][1] = 10, 10, 10
	if got := slotsOf(dec); got != want {
		t.Fatalf("slots %+v, want %+v", got, want)
	}
	mustSubmit(t, dec, flat(setViewsCmd(0, 1, 0), bindSamplersCmd(1, 0, 0)))
	want.views[0][1], want.samplers[1][0] = 0, 0
	if got := slotsOf(dec); got != want {
		t.Fatalf("after handle 0: slots %+v, want %+v", got, want)
	}
	mustSubmit(t, dec, flat(
		cmdWords(proto.CmdCreateSubCtx, 0, 1), cmdWords(proto.CmdSetSubCtx, 0, 1),
		samplerViewCmd(9, 3, proto.FormatR8G8B8A8Unorm, identitySwizzleWord), setViewsCmd(1, 0, 9),
		cmdWords(proto.CmdSetSubCtx, 0, 0)))
	if got := slotsOf(dec); got != want {
		t.Fatalf("after sub-context 1: slots %+v, want %+v", got, want)
	}
	mustSubmit(t, dec, flat(
		cmdWords(proto.CmdDestroyObject, proto.ObjectSamplerView, 9),
		cmdWords(proto.CmdDestroyObject, proto.ObjectSamplerState, 10)))
	if got := slotsOf(dec); got != (slotState{}) {
		t.Fatalf("after DESTROY_OBJECT: slots %+v, want none", got)
	}
}

// TestSamplerDesc maps the recorded sampler states to the samplers of gpu3d.
func TestSamplerDesc(t *testing.T) {
	nearest := gpu3d.SamplerDesc{MaxLOD: 1000}
	cases := []struct {
		name string
		s0   uint32
		edit func(*gpu3d.SamplerDesc)
	}{
		{"nearest repeat", nearestRepeatS0, func(*gpu3d.SamplerDesc) {}},
		{"linear clamp to edge", linearClampS0, func(d *gpu3d.SamplerDesc) {
			d.WrapS, d.WrapT, d.MinFilter, d.MagFilter = gpu3d.WrapClampToEdge, gpu3d.WrapClampToEdge, gpu3d.FilterLinear, gpu3d.FilterLinear
		}},
		{"wrap s mirror", 0x31004, func(d *gpu3d.SamplerDesc) { d.WrapS = gpu3d.WrapMirrorRepeat }},
		{"wrap s border", 0x31003, func(d *gpu3d.SamplerDesc) { d.WrapS = gpu3d.WrapClampToBorder }},
		{"wrap t clamp", 0x31010, func(d *gpu3d.SamplerDesc) { d.WrapT = gpu3d.WrapClampToEdge }},
		{"wrap r clamp", 0x31080, func(d *gpu3d.SamplerDesc) { d.WrapR = gpu3d.WrapClampToEdge }},
		{"mag linear", 0x33000, func(d *gpu3d.SamplerDesc) { d.MagFilter = gpu3d.FilterLinear }},
		{"min linear", 0x31200, func(d *gpu3d.SamplerDesc) { d.MinFilter = gpu3d.FilterLinear }},
		{"mip nearest", 0x30000, func(*gpu3d.SamplerDesc) {}},
		{"mip linear", 0x30800, func(d *gpu3d.SamplerDesc) { d.MipFilter = gpu3d.FilterLinear }},
		{"compare drops", 0x49000, func(*gpu3d.SamplerDesc) {}},
	}
	for _, c := range cases {
		want := nearest
		c.edit(&want)
		s := decodeSamplerState(flat([]uint32{1, c.s0}, floatWords(0, 0, 1000, 0, 0, 0, 0)))
		if got := s.desc(); got != want {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
	}
	s := decodeSamplerState(flat([]uint32{1, nearestRepeatS0}, floatWords(1.5, 0.5, 2.5, 0.25, 0.5, 0.75, 1)))
	want := gpu3d.SamplerDesc{LODBias: 1.5, MinLOD: 0.5, MaxLOD: 2.5, Border: [4]float32{0.25, 0.5, 0.75, 1}}
	if got := s.desc(); got != want {
		t.Errorf("floats: %+v, want %+v", got, want)
	}
	for _, b := range [][2]float32{{20, 15.99}, {-20, -16}, {-16, -16}, {15.99, 15.99}} {
		s := decodeSamplerState(flat([]uint32{1, nearestRepeatS0}, floatWords(b[0], 0, 0, 0, 0, 0, 0)))
		if got := s.desc().LODBias; got != b[1] {
			t.Errorf("LOD bias %g: %g, want %g", b[0], got, b[1])
		}
	}
}

// TestSamplerSwizzleOfFormat verifies the swizzle that a shader applies. A view of an X format reads
// 1 for the alpha component, because the device stores the fourth byte. A view of the depth format reads the
// depth in red, 0 for the green and the blue component, and 1 for the alpha component: the shader gives
// these three values, so a device needs no view that swizzles a depth format. Mesa sends the swizzle
// (r, r, r, 1) for a depth view, which stays as it is.
func TestSamplerSwizzleOfFormat(t *testing.T) {
	cases := []struct {
		format uint32
		view   tgsi.Swizzle
		want   tgsi.Swizzle
	}{
		{proto.FormatR8G8B8A8Unorm, tgsi.IdentitySwizzle, tgsi.IdentitySwizzle},
		{proto.FormatB8G8R8A8Unorm, tgsi.Swizzle{3, 2, 1, 0}, tgsi.Swizzle{3, 2, 1, 0}},
		{proto.FormatR8G8B8X8Unorm, tgsi.IdentitySwizzle, tgsi.Swizzle{0, 1, 2, tgsi.SwizzleOne}},
		{proto.FormatB8G8R8X8Unorm, tgsi.Swizzle{3, 3, 0, 4}, tgsi.Swizzle{tgsi.SwizzleOne, tgsi.SwizzleOne, 0, 4}},
		{proto.FormatR8G8B8X8Unorm, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}},
		{proto.FormatR8Unorm, tgsi.Swizzle{0, 4, 4, 5}, tgsi.Swizzle{0, 4, 4, 5}},
		{proto.FormatR16G16B16A16Float, tgsi.IdentitySwizzle, tgsi.IdentitySwizzle},
		{proto.FormatS8UintZ24Unorm, tgsi.IdentitySwizzle, tgsi.Swizzle{0, tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleOne}},
		{proto.FormatS8UintZ24Unorm, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}},
		{proto.FormatS8UintZ24Unorm, tgsi.Swizzle{3, 2, 1, 0}, tgsi.Swizzle{tgsi.SwizzleOne, tgsi.SwizzleZero, tgsi.SwizzleZero, 0}},
		{proto.FormatS8UintZ24Unorm, tgsi.Swizzle{1, tgsi.SwizzleZero, tgsi.SwizzleOne, 3},
			tgsi.Swizzle{tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleOne, tgsi.SwizzleOne}},
		{proto.FormatS8UintZ24Unorm, tgsi.Swizzle{0, 0, 0, 0}, tgsi.Swizzle{0, 0, 0, 0}},
	}
	for _, c := range cases {
		v := samplerViewObject{format: c.format, swizzle: c.view}
		if got := v.sampledSwizzle(); got != c.want {
			t.Errorf("format %d swizzle %v: %v, want %v", c.format, c.view, got, c.want)
		}
	}
}

// newTextureFixture returns the draw fixture with texFS as the fragment shader. Resource 8 is a 4 x 4
// RGBA8 texture. View 9 and the linear sampler 10 sit in slot 0 of the fragment stage.
func newTextureFixture(t *testing.T) (*Decoder, *drawDevice) {
	t.Helper()
	dec, dev := newDrawFixture(t, "fs")
	mustCreateResource(t, dec, texArgs(8, proto.FormatR8G8B8A8Unorm, 4, 4))
	mustSubmit(t, dec, flat(
		shaderCmd(3, proto.StageFragment, texFS), bindStageCmd(3, proto.StageFragment),
		samplerViewCmd(9, 8, proto.FormatR8G8B8A8Unorm, identitySwizzleWord),
		samplerStateCmd(10, linearClampS0, 0),
		setViewsCmd(1, 0, 9), bindSamplersCmd(1, 0, 10)))
	return dec, dev
}

// textureSeeds returns submits that draw with textures in both stages. FuzzDecoder uses them as seeds,
// and it creates the texture resource 8 of these draws.
func textureSeeds() [][]uint32 {
	var state []uint32
	for _, g := range drawGroups() {
		if g.name != "vs" && g.name != "fs" {
			state = append(state, g.words...)
		}
	}
	objects := flat(
		shaderCmd(2, proto.StageVertex, texVS), bindStageCmd(2, proto.StageVertex),
		shaderCmd(3, proto.StageFragment, texFS), bindStageCmd(3, proto.StageFragment),
		samplerViewCmd(9, 8, proto.FormatR8G8B8A8Unorm, 0x724),
		samplerStateCmd(10, linearClampS0, 1.5))
	return [][]uint32{
		flat(state, objects, setViewsCmd(1, 0, 9), bindSamplersCmd(1, 0, 10),
			setViewsCmd(0, 0, 9), bindSamplersCmd(0, 0, 10), plainDraw(3)),
		flat(state, objects, setViewsCmd(1, 15, 9), bindSamplersCmd(1, 0, 10, 10),
			cmdWords(proto.CmdDestroyObject, proto.ObjectSamplerView, 9), plainDraw(3)),
	}
}

// wantBinding fails the test unless b binds the texture named tex with the sampler of S0 s0.
func wantBinding(t *testing.T, b gpu3d.TextureBinding, tex string, s0 uint32) {
	t.Helper()
	if got := texName(t, b.Texture); got != tex {
		t.Errorf("texture %s, want %s", got, tex)
	}
	want := decodeSamplerState(flat([]uint32{1, s0}, floatWords(0, 0, 1000, 0, 0, 0, 0))).desc()
	if b.Sampler != want {
		t.Errorf("sampler %+v, want %+v", b.Sampler, want)
	}
}

// TestSamplerDraw draws with a texture in slot 0 of the fragment stage. The draw call binds the texture
// and the sampler, and the HLSL binds both to register 0 without a sampler heap.
func TestSamplerDraw(t *testing.T) {
	dec, dev := newTextureFixture(t)
	mustSubmit(t, dec, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	call := dev.draws[0]
	if len(call.VSTextures) != 0 || len(call.FSTextures) != 1 {
		t.Fatalf("%d vertex and %d fragment bindings, want 0 and 1", len(call.VSTextures), len(call.FSTextures))
	}
	wantBinding(t, call.FSTextures[0], "texture2", linearClampS0)
	hlsl := dev.descs[0].FragmentSource
	for _, line := range []string{"Texture2D<float4> tex0_ : register(t0);", "SamplerState samp0_ : register(s0);"} {
		if !strings.Contains(hlsl, line) {
			t.Errorf("fragment HLSL lacks %q:\n%s", line, hlsl)
		}
	}
	if strings.Contains(hlsl, "SamplerHeap") || strings.Contains(hlsl, "SamplerIndexArray") {
		t.Errorf("fragment HLSL keeps a sampler heap:\n%s", hlsl)
	}
}

// TestSamplerDrawVertexStage draws with a texture in slot 0 of the vertex stage.
func TestSamplerDrawVertexStage(t *testing.T) {
	dec, dev := newDrawFixture(t, "vs")
	mustCreateResource(t, dec, texArgs(8, proto.FormatR8G8B8A8Unorm, 4, 4))
	mustSubmit(t, dec, flat(
		shaderCmd(2, proto.StageVertex, texVS), bindStageCmd(2, proto.StageVertex),
		samplerViewCmd(9, 8, proto.FormatR8G8B8A8Unorm, identitySwizzleWord),
		samplerStateCmd(10, nearestRepeatS0, 0),
		setViewsCmd(0, 0, 9), bindSamplersCmd(0, 0, 10)))
	mustSubmit(t, dec, plainDraw(3))
	call := dev.draws[0]
	if len(call.VSTextures) != 1 || len(call.FSTextures) != 0 {
		t.Fatalf("%d vertex and %d fragment bindings, want 1 and 0", len(call.VSTextures), len(call.FSTextures))
	}
	wantBinding(t, call.VSTextures[0], "texture2", nearestRepeatS0)
	if !strings.Contains(dev.descs[0].VertexSource, "SamplerState samp0_ : register(s0);") {
		t.Errorf("vertex HLSL lacks the sampler register:\n%s", dev.descs[0].VertexSource)
	}

	// Another swizzle of the view gives another shader text.
	mustSubmit(t, dec, flat(samplerViewCmd(12, 8, proto.FormatR8G8B8A8Unorm, 0x724), setViewsCmd(0, 0, 12), plainDraw(3)))
	wantCounts(t, dev, 2, 2)
	if dev.descs[1].VertexSource == dev.descs[0].VertexSource {
		t.Error("the vertex HLSL ignores the swizzle of the view")
	}
}

// TestSamplerDrawSwizzle draws with views of other swizzles and formats. The swizzle of each view is
// part of the pipeline key, so a new swizzle makes a new pipeline and the same swizzle reuses one.
func TestSamplerDrawSwizzle(t *testing.T) {
	dec, dev := newTextureFixture(t)
	mustCreateResource(t, dec, texArgs(11, proto.FormatR8G8B8X8Unorm, 4, 4))
	mustSubmit(t, dec, flat(
		samplerViewCmd(12, 8, proto.FormatR8G8B8A8Unorm, 0x724),
		samplerViewCmd(13, 11, proto.FormatR8G8B8X8Unorm, identitySwizzleWord)))
	cases := []struct {
		view  uint32
		want  tgsi.Swizzle
		pipes int
	}{
		{9, tgsi.IdentitySwizzle, 1},
		{12, tgsi.Swizzle{tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleZero, 3}, 2},
		{13, tgsi.Swizzle{0, 1, 2, tgsi.SwizzleOne}, 3},
		{9, tgsi.IdentitySwizzle, 3},
	}
	for _, c := range cases {
		mustSubmit(t, dec, flat(setViewsCmd(1, 0, c.view), plainDraw(3)))
		if dev.pipes != c.pipes {
			t.Fatalf("view %d: %d pipelines, want %d", c.view, dev.pipes, c.pipes)
		}
		found := false
		for k := range dec.pipelines {
			found = found || k.fsViews[0] == c.want
		}
		if !found {
			t.Fatalf("view %d: no pipeline key holds the swizzle %v", c.view, c.want)
		}
	}
}

// TestSamplerDrawDepthSwizzle draws with a view of a depth texture that keeps each component. The swizzle of
// the pipeline key gives 0 for green and blue and 1 for alpha, for the shader language of each device, so the
// shader of a Vulkan device reads (D, 0, 0, 1) through an image view without a swizzle. The view of Mesa,
// (r, r, r, 1), reads the depth three times and keeps its swizzle.
func TestSamplerDrawDepthSwizzle(t *testing.T) {
	for _, lang := range []gpu3d.ShaderLanguage{gpu3d.ShaderHLSL, gpu3d.ShaderMSL, gpu3d.ShaderSPIRV} {
		dec, dev := newTextureFixture(t)
		dev.lang = lang
		mustCreateResource(t, dec, depthTexArgs(30, 4, 4, proto.BindDepthStencil|proto.BindSamplerView))
		for i, c := range []struct {
			word uint32
			want tgsi.Swizzle
		}{
			{identitySwizzleWord, tgsi.Swizzle{0, tgsi.SwizzleZero, tgsi.SwizzleZero, tgsi.SwizzleOne}},
			{0xa00, tgsi.Swizzle{0, 0, 0, tgsi.SwizzleOne}},
		} {
			view := uint32(31 + i)
			mustSubmit(t, dec, flat(samplerViewCmd(view, 30, proto.FormatS8UintZ24Unorm, c.word), setViewsCmd(1, 0, view), plainDraw(3)))
			wantCounts(t, dev, i+1, i+1)
			found := false
			for k := range dec.pipelines {
				found = found || k.fsViews[0] == c.want
			}
			if !found {
				t.Errorf("language %d, swizzle word %#x: no pipeline key holds the swizzle %v", lang, c.word, c.want)
			}
		}
	}
}

// TestSamplerDrawRefusals refuses each draw whose view or sampler a draw cannot use. Each refusal names
// the reason, makes no draw call, and the next draw with slot 0 restored runs.
func TestSamplerDrawRefusals(t *testing.T) {
	rgba := uint32(proto.FormatR8G8B8A8Unorm)
	view := func(resource, format, layers, levels uint32) []uint32 {
		return flat(viewWordsCmd(20, resource, format, layers, levels, identitySwizzleWord), setViewsCmd(1, 0, 20))
	}
	noSampled := texArgs(21, proto.FormatR8G8B8A8Unorm, 4, 4)
	noSampled.Bind = proto.BindRenderTarget
	depth := texArgs(22, proto.FormatZ24X8Unorm, 4, 4)
	cases := []struct {
		name string
		cmd  []uint32
		want string
	}{
		{"no view", setViewsCmd(1, 0, 0), "no sampler view in slot 0 of the fragment stage"},
		{"no sampler", bindSamplersCmd(1, 0, 0), "no sampler state in slot 0 of the fragment stage"},
		{"unknown resource", view(99, rgba, 0, 0), "SAMPLER_VIEW handle 20: resource 99: unknown handle"},
		{"buffer", view(2, proto.FormatR8Unorm, 0, 95), "SAMPLER_VIEW handle 20: resource 2: not a color texture"},
		{"depth", view(22, rgba, 0, 0), "SAMPLER_VIEW handle 20: resource 22: depth record has no GPU object"},
		{"level 1", view(8, rgba, 0, 0x101), "SAMPLER_VIEW handle 20: levels 1 to 1, only level 0 is supported"},
		{"last level 1", view(8, rgba, 0, 0x100), "SAMPLER_VIEW handle 20: levels 0 to 1, only level 0 is supported"},
		{"layer 1", view(8, rgba, 0x10001, 0), "SAMPLER_VIEW handle 20: layers 1 to 1, only layer 0 is supported"},
		{"format", view(8, proto.FormatB8G8R8A8Unorm, 0, 0), "SAMPLER_VIEW handle 20: format 1 does not match the format 67 of resource 8"},
		{"no sampler bind", view(21, rgba, 0, 0), "SAMPLER_VIEW handle 20: resource 21 has no sampler view bind flag"},
		{"draw target", view(1, rgba, 0, 0), "SAMPLER_VIEW handle 20: resource 1 is the color surface of the draw"},
		{"unit 16", flat(shaderCmd(30, proto.StageFragment, unit16FS), bindStageCmd(30, proto.StageFragment)),
			"SAMP[16] of the fragment shader is above slot 15"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newTextureFixture(t)
			mustCreateResource(t, dec, noSampled)
			mustCreateResource(t, dec, depth)
			mustSubmit(t, dec, c.cmd)
			wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", c.want)
			wantCounts(t, dev, 0, 0)
			mustSubmit(t, dec, flat(
				bindStageCmd(3, proto.StageFragment), setViewsCmd(1, 0, 9), bindSamplersCmd(1, 0, 10), plainDraw(3)))
			wantCounts(t, dev, 1, 1)
		})
	}
}

// TestSamplerDrawUnrefResource refuses a draw after the resource of its view is removed.
func TestSamplerDrawUnrefResource(t *testing.T) {
	dec, dev := newTextureFixture(t)
	if err := dec.UnrefResource(8); err != nil {
		t.Fatal(err)
	}
	wantCommandErr(t, dec.Submit(plainDraw(3)), 0, "DRAW_VBO", "SAMPLER_VIEW handle 9: resource 8: unknown handle")
	wantCounts(t, dev, 0, 0)
}
