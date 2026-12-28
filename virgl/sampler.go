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
	"fmt"
	"math"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Field values of the sampler objects. Each position and value comes from a recording. The README of
// testdata/limited names the recording that proves each one.
const (
	maxSamplerSlots   = tgsi.MaxSamplerUnits // view and sampler slots of one stage
	viewTargetOfRes   = 0                    // view target 0: the target of the resource
	viewTarget2D      = 2                    // view target of a 2D texture
	swizzleBits       = 3                    // bits of one swizzle component
	swizzleGreen      = 1                    // swizzle value that selects the second component
	swizzleBlue       = 2                    // swizzle value that selects the third component
	swizzleAlpha      = 3                    // swizzle value that selects the fourth component
	filterLinear      = 1                    // largest min or mag filter: 0 nearest, 1 linear
	mipFilterNone     = 2                    // largest mip filter: 0 nearest, 1 linear, 2 none
	minSamplerLODBias = -16                  // smallest LOD bias of gpu3d.SamplerDesc
	maxSamplerLODBias = 15.99                // largest LOD bias of gpu3d.SamplerDesc
)

// samplerWraps maps the wrap values of S0 to the wraps of gpu3d. Every other value is refused.
var samplerWraps = map[uint8]gpu3d.Wrap{
	0: gpu3d.WrapRepeat,
	2: gpu3d.WrapClampToEdge,
	3: gpu3d.WrapClampToBorder,
	4: gpu3d.WrapMirrorRepeat,
}

// stageNames names the vertex and the fragment stage in errors.
var stageNames = [...]string{proto.StageVertex: "vertex", proto.StageFragment: "fragment"}

// samplerViewObject is a SAMPLER_VIEW object. Words 3 and 4 hold layers and levels for a texture.
type samplerViewObject struct {
	resource              uint32       // word 1
	format                uint32       // word 2 bits 0 to 23
	target                uint32       // word 2 bits 24 to 31, 0 is the target of the resource
	firstLayer, lastLayer uint32       // word 3 bits 0 to 15 and 16 to 31
	firstLevel, lastLevel uint32       // word 4 bits 0 to 7 and 8 to 15
	swizzle               tgsi.Swizzle // word 5: r, g, b, and a in bits 0 to 2, 3 to 5, 6 to 8, and 9 to 11
}

// samplerStateObject is a SAMPLER_STATE object. No recording sets S0 bits 19 to 31, and the decoder
// ignores them.
type samplerStateObject struct {
	wrapS, wrapT, wrapR uint8      // S0 bits 0 to 2, 3 to 5, and 6 to 8
	minFilter           uint8      // S0 bits 9 and 10
	mipFilter           uint8      // S0 bits 11 and 12
	magFilter           uint8      // S0 bits 13 and 14
	compare             bool       // S0 bit 15
	compareFunc         uint8      // S0 bits 16 to 18
	lodBias             float32    // word 2
	minLOD, maxLOD      float32    // words 3 and 4
	border              [4]float32 // words 5 to 8
}

// decodeSamplerView reads a SAMPLER_VIEW. args holds the handle, then five words.
func decodeSamplerView(args []uint32) samplerViewObject {
	v := samplerViewObject{
		resource:   args[1],
		format:     field(args[2], 0, 24),
		target:     field(args[2], 24, 8),
		firstLayer: field(args[3], 0, 16),
		lastLayer:  field(args[3], 16, 16),
		firstLevel: field(args[4], 0, 8),
		lastLevel:  field(args[4], 8, 8),
	}
	for i := range v.swizzle {
		v.swizzle[i] = uint8(field(args[5], uint(swizzleBits*i), swizzleBits))
	}
	return v
}

// validate refuses a view that no draw can use: a target other than 2D, a format that no texture
// samples, or a swizzle value above SwizzleOne. The depth format 20 is a sampled format. A draw
// verifies the resource, the levels, and the layers.
func (v samplerViewObject) validate(handle uint32) error {
	if v.target != viewTargetOfRes && v.target != viewTarget2D {
		return fmt.Errorf("virgl: SAMPLER_VIEW handle %d: target %d is not supported, only 2D", handle, v.target)
	}
	if !sampledFormat(v.format) {
		return fmt.Errorf("virgl: SAMPLER_VIEW handle %d: format %d is not a sampled format", handle, v.format)
	}
	for i, c := range v.swizzle {
		if c > tgsi.SwizzleOne {
			return fmt.Errorf("virgl: SAMPLER_VIEW handle %d: swizzle component %d is %d, the limit is %d",
				handle, i, c, tgsi.SwizzleOne)
		}
	}
	return nil
}

// sampledSwizzle returns the swizzle that the shader applies to a sampled value. The device stores the
// fourth byte of an X format, and a shader reads it. So a component that selects it gives 1.
//
// A sample of the depth format is (D, 0, 0, 1). Direct3D 11 and Metal give that value. Vulkan gives it only
// through an image view with a swizzle, which a device cannot use for each depth format, so a Vulkan device
// samples through a view that keeps each component. The shader then gets the three components that are not
// the depth from the swizzle and not from the device: a component that selects green or blue gives 0, and
// one that selects alpha gives 1. The result is the same on each device.
func (v samplerViewObject) sampledSwizzle() tgsi.Swizzle {
	sw := v.swizzle
	switch v.format {
	case proto.FormatR8G8B8X8Unorm, proto.FormatB8G8R8X8Unorm:
		for i, c := range sw {
			if c == swizzleAlpha {
				sw[i] = tgsi.SwizzleOne
			}
		}
	case proto.FormatS8UintZ24Unorm:
		for i, c := range sw {
			switch c {
			case swizzleGreen, swizzleBlue:
				sw[i] = tgsi.SwizzleZero
			case swizzleAlpha:
				sw[i] = tgsi.SwizzleOne
			}
		}
	}
	return sw
}

// decodeSamplerState reads a SAMPLER_STATE. args holds the handle, S0, and seven float words.
func decodeSamplerState(args []uint32) samplerStateObject {
	s0 := args[1]
	s := samplerStateObject{
		wrapS:       uint8(field(s0, 0, 3)),
		wrapT:       uint8(field(s0, 3, 3)),
		wrapR:       uint8(field(s0, 6, 3)),
		minFilter:   uint8(field(s0, 9, 2)),
		mipFilter:   uint8(field(s0, 11, 2)),
		magFilter:   uint8(field(s0, 13, 2)),
		compare:     bitSet(s0, 15),
		compareFunc: uint8(field(s0, 16, 3)),
		lodBias:     math.Float32frombits(args[2]),
		minLOD:      math.Float32frombits(args[3]),
		maxLOD:      math.Float32frombits(args[4]),
	}
	for i := range s.border {
		s.border[i] = math.Float32frombits(args[5+i])
	}
	return s
}

// validate refuses a wrap without a gpu3d wrap, a filter value without a meaning, a value that is not
// finite, and a min LOD above the max LOD.
func (s samplerStateObject) validate(handle uint32) error {
	for i, w := range [3]uint8{s.wrapS, s.wrapT, s.wrapR} {
		if _, ok := samplerWraps[w]; !ok {
			return fmt.Errorf("virgl: SAMPLER_STATE handle %d: wrap %c is %d, want 0, 2, 3, or 4", handle, "str"[i], w)
		}
	}
	switch {
	case s.minFilter > filterLinear:
		return fmt.Errorf("virgl: SAMPLER_STATE handle %d: min filter %d, want 0 or 1", handle, s.minFilter)
	case s.magFilter > filterLinear:
		return fmt.Errorf("virgl: SAMPLER_STATE handle %d: mag filter %d, want 0 or 1", handle, s.magFilter)
	case s.mipFilter > mipFilterNone:
		return fmt.Errorf("virgl: SAMPLER_STATE handle %d: mip filter %d, want 0, 1, or 2", handle, s.mipFilter)
	}
	values := []struct {
		name string
		v    float32
	}{
		{"LOD bias", s.lodBias}, {"min LOD", s.minLOD}, {"max LOD", s.maxLOD},
		{"border color", s.border[0]}, {"border color", s.border[1]}, {"border color", s.border[2]}, {"border color", s.border[3]},
	}
	for _, f := range values {
		if math.IsNaN(float64(f.v)) || math.IsInf(float64(f.v), 0) {
			return fmt.Errorf("virgl: SAMPLER_STATE handle %d: %s is not finite", handle, f.name)
		}
	}
	if s.minLOD > s.maxLOD {
		return fmt.Errorf("virgl: SAMPLER_STATE handle %d: min LOD %g is above max LOD %g", handle, s.minLOD, s.maxLOD)
	}
	return nil
}

// desc returns the gpu3d sampler of a valid state. A texture has one level, so the mip filter none
// reads it as the nearest level does. The LOD bias is cut to the range of gpu3d. The compare mode is
// dropped. It applies to depth textures only, and a draw refuses it for a view of a depth texture.
func (s samplerStateObject) desc() gpu3d.SamplerDesc {
	mip := gpu3d.FilterNearest
	if s.mipFilter == filterLinear {
		mip = gpu3d.FilterLinear
	}
	return gpu3d.SamplerDesc{
		WrapS:     samplerWraps[s.wrapS],
		WrapT:     samplerWraps[s.wrapT],
		WrapR:     samplerWraps[s.wrapR],
		MinFilter: gpu3d.Filter(s.minFilter),
		MagFilter: gpu3d.Filter(s.magFilter),
		MipFilter: mip,
		LODBias:   min(max(s.lodBias, minSamplerLODBias), maxSamplerLODBias),
		MinLOD:    s.minLOD,
		MaxLOD:    s.maxLOD,
		Border:    s.border,
	}
}

// setSamplerViews stores the views of SET_SAMPLER_VIEWS. args holds the stage, the start slot, and
// one handle for each slot. Handle 0 empties a slot. The command changes nothing when it fails.
func (c *subContext) setSamplerViews(args []uint32) error {
	stage, start, handles, err := samplerSlots(args)
	if err != nil {
		return err
	}
	if err := c.verifySlotHandles(stage, handles, proto.ObjectSamplerView); err != nil {
		return err
	}
	if stage <= proto.StageFragment {
		copy(c.views[stage][start:], handles)
	}
	return nil
}

// bindSamplerStates stores the states of BIND_SAMPLER_STATES. args holds the stage, the start slot,
// and one handle for each slot. No recording has a start slot other than 0, so only 0 is accepted.
// Handle 0 empties a slot. The command changes nothing when it fails.
func (c *subContext) bindSamplerStates(args []uint32) error {
	stage, start, handles, err := samplerSlots(args)
	if err != nil {
		return err
	}
	if start != 0 {
		return fmt.Errorf("virgl: start slot %d, want 0", start)
	}
	if err := c.verifySlotHandles(stage, handles, proto.ObjectSamplerState); err != nil {
		return err
	}
	if stage <= proto.StageFragment {
		copy(c.samplers[stage][:], handles)
	}
	return nil
}

// samplerSlots returns the stage, the start slot, and the handles of a slot command. The slots must
// fit in the 16 slots of a stage.
func samplerSlots(args []uint32) (stage, start uint32, handles []uint32, err error) {
	if len(args) < 2 {
		return 0, 0, nil, fmt.Errorf("virgl: got %d words, want at least 2", len(args))
	}
	stage, start, handles = args[0], args[1], args[2:]
	if stage > maxShaderStage {
		return 0, 0, nil, fmt.Errorf("virgl: stage %d is not in 0 to %d", stage, maxShaderStage)
	}
	if uint64(start)+uint64(len(handles)) > maxSamplerSlots {
		return 0, 0, nil, fmt.Errorf("virgl: slot %d with %d entries is above the limit of %d slots",
			start, len(handles), maxSamplerSlots)
	}
	return stage, start, handles, nil
}

// verifySlotHandles fails unless each handle is 0 or an object of type obj. A stage other than vertex
// and fragment takes only handle 0.
func (c *subContext) verifySlotHandles(stage uint32, handles []uint32, obj uint8) error {
	name := proto.ObjectName(obj)
	for _, h := range handles {
		if h == 0 {
			continue
		}
		if stage > proto.StageFragment {
			return fmt.Errorf("virgl: stage %d takes no %s objects", stage, name)
		}
		v, ok := c.objects[h]
		if !ok {
			return fmt.Errorf("virgl: %s handle %d: unknown handle", name, h)
		}
		if objectType(v) != obj {
			return fmt.Errorf("virgl: %s handle %d: the handle is a %s object", name, h, proto.ObjectName(objectType(v)))
		}
	}
	return nil
}

// stageTextures returns the texture bindings of the sampler units of s and puts the swizzle of each
// unit in sw. Binding u serves unit u, and a binding without a unit stays empty. target and depth are
// the color target and the depth target of the draw. The depth target is nil when the draw has none.
func (d *Decoder) stageTextures(sub *subContext, s *tgsi.Shader, stage uint32, target, depth gpu3d.Texture,
	sw *[maxSamplerSlots]tgsi.Swizzle) ([]gpu3d.TextureBinding, error) {
	units := tgsi.SamplerUnits(s)
	if len(units) == 0 {
		return nil, nil
	}
	last := units[len(units)-1]
	if last >= maxSamplerSlots {
		return nil, fmt.Errorf("virgl: SAMP[%d] of the %s shader is above slot %d", last, stageNames[stage], maxSamplerSlots-1)
	}
	out := make([]gpu3d.TextureBinding, last+1)
	for _, u := range units {
		b, swizzle, err := d.unitBinding(sub, stage, u, target, depth)
		if err != nil {
			return nil, err
		}
		out[u], sw[u] = b, swizzle
	}
	return out, nil
}

// unitBinding returns the texture binding and the swizzle of sampler unit u of a stage. The slot u of
// the stage needs a view and a sampler state. A view of a depth texture needs a sampler state without
// the compare mode.
func (d *Decoder) unitBinding(sub *subContext, stage uint32, u int, target, depth gpu3d.Texture) (gpu3d.TextureBinding, tgsi.Swizzle, error) {
	vh, sh := sub.views[stage][u], sub.samplers[stage][u]
	if vh == 0 {
		return gpu3d.TextureBinding{}, tgsi.Swizzle{}, fmt.Errorf("virgl: no sampler view in slot %d of the %s stage", u, stageNames[stage])
	}
	if sh == 0 {
		return gpu3d.TextureBinding{}, tgsi.Swizzle{}, fmt.Errorf("virgl: no sampler state in slot %d of the %s stage", u, stageNames[stage])
	}
	// DESTROY_OBJECT empties each slot of the object, so both handles name objects of their type.
	view, viewOK := sub.objects[vh].(samplerViewObject)
	state, stateOK := sub.objects[sh].(samplerStateObject)
	if !viewOK || !stateOK {
		return gpu3d.TextureBinding{}, tgsi.Swizzle{}, fmt.Errorf("virgl: slot %d of the %s stage names a removed object", u, stageNames[stage])
	}
	tex, err := d.viewTexture(vh, view, target, depth)
	if err != nil {
		return gpu3d.TextureBinding{}, tgsi.Swizzle{}, err
	}
	if state.compare && isDepthFormat(view.format) {
		return gpu3d.TextureBinding{}, tgsi.Swizzle{}, fmt.Errorf(
			"virgl: SAMPLER_STATE handle %d: the compare mode of a depth view is not supported", sh)
	}
	return gpu3d.TextureBinding{Texture: tex, Sampler: state.desc()}, view.sampledSwizzle(), nil
}

// viewTexture returns the texture of a view. The view must name level 0 and layer 0 of a color texture
// or a depth texture with the format of the view and the sampler view bind flag. The texture must not
// be the color target or the depth target of the draw.
func (d *Decoder) viewTexture(handle uint32, v samplerViewObject, target, depth gpu3d.Texture) (gpu3d.Texture, error) {
	tex, res, err := d.res.sampledTexture(v.resource)
	if err != nil {
		return nil, &contextError{place: fmt.Sprintf("SAMPLER_VIEW handle %d", handle), err: err}
	}
	switch {
	case v.firstLevel != 0 || v.lastLevel != 0:
		err = fmt.Errorf("levels %d to %d, only level 0 is supported", v.firstLevel, v.lastLevel)
	case v.firstLayer != 0 || v.lastLayer != 0:
		err = fmt.Errorf("layers %d to %d, only layer 0 is supported", v.firstLayer, v.lastLayer)
	case v.format != res.args.Format:
		err = fmt.Errorf("format %d does not match the format %d of resource %d", v.format, res.args.Format, v.resource)
	case !sampledBind(res):
		err = fmt.Errorf("resource %d has no sampler view bind flag", v.resource)
	case tex == target:
		err = fmt.Errorf("resource %d is the color surface of the draw", v.resource)
	case depth != nil && tex == depth:
		err = fmt.Errorf("resource %d is the depth surface of the draw", v.resource)
	}
	if err != nil {
		return nil, fmt.Errorf("virgl: SAMPLER_VIEW handle %d: %w", handle, err)
	}
	return tex, nil
}

// sampledBind reports whether a texture resource has the bind flags of a sampled texture. A color
// texture without a render target or sampler view flag is sampled. A depth texture needs the sampler
// view flag.
func sampledBind(r *resource) bool {
	if r.kind == kindDepthTexture {
		return depthUsage(r.args.Bind)&gpu3d.UsageSampled != 0
	}
	return textureUsage(r.args.Bind)&gpu3d.UsageSampled != 0
}
