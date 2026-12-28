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
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxFailureEntries is the largest number of entries in the record of failed pipelines of a device.
	maxFailureEntries = 256
	// maxErrorBytes is the largest length of an error of NewPipeline and of Lost, and of the text that
	// the record keeps for one failed pipeline, in bytes.
	maxErrorBytes = 4096
	// maxStateCache is the largest number of sampler states in the cache of a device.
	maxStateCache = 256
	// maxPipelineVariants is the largest number of Vulkan pipelines of one pipeline with a fixed stride,
	// see pipelineVulkan.
	maxPipelineVariants = 4
	// lodClampNone is the upper bound of the level of detail of every sampler: no bound. It is
	// VK_LOD_CLAMP_NONE.
	lodClampNone = 1000
)

// failureKey names one pipeline that failed: the SHA-256 of its descriptor with both modules.
type failureKey [sha256.Size]byte

// failedPipeline is one entry of a failure record: the key of a pipeline and the error text of its
// creation.
type failedPipeline struct {
	key  failureKey
	text string
}

// failureRecord keeps the error text of each pipeline that Vulkan refused on one device. It holds at
// most maxFailureEntries entries and the first maxErrorBytes of each text. An add to a full record
// removes the least recently used entry first. Only the goroutine of the device uses it.
type failureRecord struct {
	entries map[failureKey]*list.Element // the element of each key in the list order
	order   *list.List                   // the entries, the most recently used first
}

// newFailureRecord returns an empty failure record.
func newFailureRecord() failureRecord {
	return failureRecord{entries: map[failureKey]*list.Element{}, order: list.New()}
}

// get returns a new error with the recorded text of key, and marks the entry as the most recently used
// one. It returns nil when the record does not hold key.
func (r *failureRecord) get(key failureKey) error {
	e, ok := r.entries[key]
	if !ok {
		return nil
	}
	r.order.MoveToFront(e)
	return errors.New(e.Value.(*failedPipeline).text)
}

// add keeps the first maxErrorBytes of the text of err under key, which the record does not hold. When
// the record is full, it first removes the least recently used entry.
func (r *failureRecord) add(key failureKey, err error) {
	if r.order.Len() >= maxFailureEntries {
		last := r.order.Remove(r.order.Back()).(*failedPipeline)
		delete(r.entries, last.key)
	}
	text := truncateUTF8(err.Error(), maxErrorBytes)
	r.entries[key] = r.order.PushFront(&failedPipeline{key: key, text: text})
}

// len returns the number of entries.
func (r *failureRecord) len() int {
	return r.order.Len()
}

// reset removes every entry. Close of the device calls it.
func (r *failureRecord) reset() {
	clear(r.entries)
	r.order.Init()
}

// failureKeyOf returns the key of the pipeline of desc in the failure record. It covers each field of
// the descriptor, because Vulkan can refuse one state of a shader pair and accept another one. The key
// holds no byte of a module.
func failureKeyOf(desc *gpu3d.PipelineDesc) failureKey {
	h := sha256.New()
	vs, fs := sha256.Sum256([]byte(desc.VertexSource)), sha256.Sum256([]byte(desc.FragmentSource))
	h.Write(vs[:])
	h.Write(fs[:])
	fmt.Fprintf(h, "%q %q %v %v %d %t %t %d %t %d %v", desc.VertexEntry, desc.FragmentEntry, desc.Attributes, desc.Blend,
		desc.CullFace, desc.FrontCCW, desc.Scissor, desc.TargetFormat, desc.HasDepth, desc.Topology, desc.StaticStrides)
	return failureKey(h.Sum(nil))
}

// truncateUTF8 returns the start of s with at most n bytes. The cut keeps whole UTF-8 characters. The
// start of a longer text is a copy, so it does not keep the memory of s alive.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// limitText returns s as valid UTF-8 without a control character except newline and tab, and with at
// most maxErrorBytes. The cut keeps whole UTF-8 characters.
func limitText(s string) string {
	return truncateUTF8(strings.Map(keepErrorRune, strings.ToValidUTF8(s, "\uFFFD")), maxErrorBytes)
}

// keepErrorRune returns r, or -1 to drop it, when r is a control character other than newline and tab.
func keepErrorRune(r rune) rune {
	if unicode.IsControl(r) && r != '\n' && r != '\t' {
		return -1
	}
	return r
}

// limitedError is an error with a limited text. Its cause is one of the errors that limitError keeps,
// and nil for another error. It does not hold the error with the complete text.
type limitedError struct {
	text  string
	cause error
}

// Error returns the limited text.
func (e *limitedError) Error() string { return e.text }

// Unwrap returns the cause, or nil.
func (e *limitedError) Unwrap() error { return e.cause }

// limitError returns an error whose text is limitText of the text of err. The error wraps
// gpu3d.ErrCompilerUnavailable or errors.ErrUnsupported when err does, and no other error.
func limitError(err error) error {
	limited := &limitedError{text: limitText(err.Error())}
	switch {
	case errors.Is(err, gpu3d.ErrCompilerUnavailable):
		limited.cause = gpu3d.ErrCompilerUnavailable
	case errors.Is(err, errors.ErrUnsupported):
		limited.cause = errors.ErrUnsupported
	}
	return limited
}

// transient reports whether err is a failure of the system and not of the pipeline that Vulkan was to
// create: the host or the device has no memory, or the driver gave no reason. The next pipeline with
// the same descriptor can work, so the device does not record such a failure.
func transient(err error) bool {
	var res *resultError
	if errors.Is(err, errOutOfHostMemory) || errors.Is(err, errOutOfDeviceMemory) {
		return true
	}
	return errors.As(err, &res) && res.res == vkErrorUnknown
}

// Numbers of the SPIR-V specification that the device reads in a module.
const (
	spirvMagic       = 0x07230203
	spirvHeaderWords = 5 // magic number, version, generator, bound of the ids, and schema

	spirvOpTypeInt        = 21
	spirvOpTypeFloat      = 22
	spirvOpTypeVector     = 23
	spirvOpTypeMatrix     = 24
	spirvOpTypeArray      = 28
	spirvOpTypeStruct     = 30
	spirvOpTypePointer    = 32
	spirvOpConstant       = 43
	spirvOpVariable       = 59
	spirvOpDecorate       = 71
	spirvOpMemberDecorate = 72

	spirvDecorationArrayStride   = 6
	spirvDecorationMatrixStride  = 7
	spirvDecorationBinding       = 33
	spirvDecorationDescriptorSet = 34
	spirvDecorationOffset        = 35

	spirvStorageClassUniform = 2
)

// spirvWords returns the words of a SPIR-V module in the bytes of src. It returns an error for bytes
// without the header of a module. The error holds no byte of src.
func spirvWords(src string) ([]uint32, error) {
	if len(src) < 4*spirvHeaderWords || len(src)%4 != 0 || binary.LittleEndian.Uint32([]byte(src[:4])) != spirvMagic {
		return nil, fmt.Errorf("SPIR-V module of %d bytes has no header of a module", len(src))
	}
	words := make([]uint32, len(src)/4)
	for i := range words {
		words[i] = uint32(src[4*i]) | uint32(src[4*i+1])<<8 | uint32(src[4*i+2])<<16 | uint32(src[4*i+3])<<24
	}
	return words, nil
}

// spirvType is one type of a module that can be a part of a uniform block.
type spirvType struct {
	op       uint32
	operands []uint32 // the words after the result id
}

// spirvMember names one member of a structure type.
type spirvMember struct {
	structure, member uint32
}

// uniformBlockBytes returns the number of bytes of the uniform block at the binding 0 of the
// descriptor set of a module: the constants that the stage reads. It returns 0 for a module without
// such a block. The flag is false when the module has a block and the function cannot tell its size,
// and the device then takes the largest block.
//
// The size is that of the explicit layout of the block: the largest end of a member. The device zeros
// a block of constants up to that size, so a shader never reads the constants of an older draw.
func uniformBlockBytes(words []uint32, set uint32) (int, bool) {
	types := map[uint32]spirvType{}
	constants := map[uint32]uint32{}
	sets, bindings, arrayStrides := map[uint32]uint32{}, map[uint32]uint32{}, map[uint32]uint32{}
	offsets, matrixStrides := map[spirvMember]uint32{}, map[spirvMember]uint32{}
	var blocks []uint32 // the pointer types of the variables of the storage class Uniform, with their ids
	for i := spirvHeaderWords; i < len(words); {
		op, n := words[i]&0xffff, int(words[i]>>16)
		if n == 0 || i+n > len(words) {
			return 0, false
		}
		in := words[i+1 : i+n]
		switch op {
		case spirvOpTypeInt, spirvOpTypeFloat, spirvOpTypeVector, spirvOpTypeMatrix, spirvOpTypeArray, spirvOpTypeStruct, spirvOpTypePointer:
			if len(in) >= 1 {
				types[in[0]] = spirvType{op: op, operands: in[1:]}
			}
		case spirvOpConstant:
			if len(in) >= 3 {
				constants[in[1]] = in[2]
			}
		case spirvOpVariable:
			if len(in) >= 3 && in[2] == spirvStorageClassUniform {
				blocks = append(blocks, in[0], in[1])
			}
		case spirvOpDecorate:
			if len(in) >= 3 {
				switch in[1] {
				case spirvDecorationDescriptorSet:
					sets[in[0]] = in[2]
				case spirvDecorationBinding:
					bindings[in[0]] = in[2]
				case spirvDecorationArrayStride:
					arrayStrides[in[0]] = in[2]
				}
			}
		case spirvOpMemberDecorate:
			if len(in) >= 4 {
				switch in[2] {
				case spirvDecorationOffset:
					offsets[spirvMember{in[0], in[1]}] = in[3]
				case spirvDecorationMatrixStride:
					matrixStrides[spirvMember{in[0], in[1]}] = in[3]
				}
			}
		}
		i += n
	}

	// sizeOf returns the bytes of a type. matrixStride is the stride of the columns when the type is a
	// matrix, or an array of matrices, of a member with that decoration.
	var sizeOf func(id, matrixStride uint32, depth int) (uint64, bool)
	sizeOf = func(id, matrixStride uint32, depth int) (uint64, bool) {
		t, ok := types[id]
		if !ok || depth > 16 {
			return 0, false
		}
		switch t.op {
		case spirvOpTypeInt, spirvOpTypeFloat:
			if len(t.operands) < 1 {
				return 0, false
			}
			return uint64(t.operands[0] / 8), true
		case spirvOpTypeVector:
			if len(t.operands) < 2 {
				return 0, false
			}
			n, ok := sizeOf(t.operands[0], 0, depth+1)
			return n * uint64(t.operands[1]), ok
		case spirvOpTypeMatrix:
			if len(t.operands) < 2 || matrixStride == 0 {
				return 0, false
			}
			return uint64(matrixStride) * uint64(t.operands[1]), true
		case spirvOpTypeArray:
			if len(t.operands) < 2 {
				return 0, false
			}
			length, ok := constants[t.operands[1]]
			stride := arrayStrides[id]
			if !ok || stride == 0 {
				return 0, false
			}
			return uint64(stride) * uint64(length), true
		case spirvOpTypeStruct:
			var end uint64
			for m, member := range t.operands {
				key := spirvMember{id, uint32(m)}
				offset, ok := offsets[key]
				if !ok {
					return 0, false
				}
				n, ok := sizeOf(member, matrixStrides[key], depth+1)
				if !ok {
					return 0, false
				}
				end = max(end, uint64(offset)+n)
			}
			return end, true
		}
		return 0, false
	}
	for i := 0; i < len(blocks); i += 2 {
		pointer, id := blocks[i], blocks[i+1]
		if s, ok := sets[id]; !ok || s != set || bindings[id] != 0 {
			continue
		}
		if _, ok := bindings[id]; !ok {
			continue
		}
		t, ok := types[pointer]
		if !ok || t.op != spirvOpTypePointer || len(t.operands) < 2 {
			return 0, false
		}
		n, ok := sizeOf(t.operands[1], 0, 0)
		if !ok || n > 1<<30 {
			return 0, false
		}
		return int(n), true
	}
	return 0, true
}

// samplerKey is the part of a sampler state that changes what a read of a 2D texture of one level
// gives. Equal keys share one sampler.
type samplerKey struct {
	wrapS, wrapT gpu3d.Wrap
	min, mag     gpu3d.Filter
	border       uint32  // a vkBorderColor value; 0 unless a wrap is WrapClampToBorder
	bias         float32 // 0 unless the two filters differ
}

// samplerState is a sampler of the cache of a device.
type samplerState struct {
	handle vkSampler
	// id names the sampler in the key of a descriptor set.
	id uint64
	// used is the number of the last command buffer with a draw that reads the sampler, or 0.
	used uint64
}

// borderColors are the border colors of Vulkan without an extension.
var borderColors = map[[4]float32]uint32{
	{0, 0, 0, 0}: vkBorderColorFloatTransparentBlack,
	{0, 0, 0, 1}: vkBorderColorFloatOpaqueBlack,
	{1, 1, 1, 1}: vkBorderColorFloatOpaqueWhite,
}

// samplerKeyOf returns the key of the sampler state s, which SamplerDesc.Validate accepted. It drops
// what a read of a 2D texture of one level does not use:
//
//   - WrapR, because the texture has two coordinates, and MipFilter, because it has one level.
//   - Border, unless WrapS or WrapT is WrapClampToBorder.
//   - The range of the level of detail. It only selects the filter: the magnification filter at a
//     level of 0 or below, and the minification filter above 0. So a range of levels at or below 0
//     gives the magnification filter for both, and a range above 0 gives the minification filter for
//     both.
//   - LODBias, unless the two filters still differ. The bias moves the level of detail, which selects
//     one of them.
//
// Vulkan has three border colors without an extension. The device refuses another border color of a
// wrap that reads it, and a bias above the limit of the driver. It does not replace them with a near
// state, which would draw wrong texels without a notice.
func (d *DeviceVulkan) samplerKeyOf(s gpu3d.SamplerDesc) (samplerKey, error) {
	k := samplerKey{wrapS: s.WrapS, wrapT: s.WrapT, min: s.MinFilter, mag: s.MagFilter}
	if s.WrapS == gpu3d.WrapClampToBorder || s.WrapT == gpu3d.WrapClampToBorder {
		border, ok := borderColors[s.Border]
		if !ok {
			return samplerKey{}, fmt.Errorf("vulkan: SamplerDesc.Border %v is not a border color of Vulkan, which has (0, 0, 0, 0), (0, 0, 0, 1), and (1, 1, 1, 1)", s.Border)
		}
		k.border = border
	}
	if s.MinFilter != s.MagFilter {
		switch {
		case s.MaxLOD <= 0:
			k.min = k.mag
		case s.MinLOD > 0:
			k.mag = k.min
		default:
			limit := d.dev.info.properties.limits.maxSamplerLodBias
			if s.LODBias > limit || s.LODBias < -limit {
				return samplerKey{}, fmt.Errorf("vulkan: SamplerDesc.LODBias %g is outside the limit %g of the device", s.LODBias, limit)
			}
			// The sum with 0 makes -0 the same key as 0.
			k.bias = s.LODBias + 0
		}
	}
	return k, nil
}

// wrapModes maps a gpu3d wrap to a Vulkan address mode.
var wrapModes = [...]uint32{
	gpu3d.WrapRepeat:        vkSamplerAddressModeRepeat,
	gpu3d.WrapClampToEdge:   vkSamplerAddressModeClampToEdge,
	gpu3d.WrapClampToBorder: vkSamplerAddressModeClampToBorder,
	gpu3d.WrapMirrorRepeat:  vkSamplerAddressModeMirroredRepeat,
}

// filters maps a gpu3d filter to a Vulkan filter.
var filters = [...]uint32{
	gpu3d.FilterNearest: vkFilterNearest,
	gpu3d.FilterLinear:  vkFilterLinear,
}

// newSampler creates the sampler of the key. The caller owns it.
func (d *DeviceVulkan) newSampler(k samplerKey) (*samplerState, error) {
	handle, err := d.dev.createSampler(&vkSamplerCreateInfo{
		sType:         vkStructureTypeSamplerCreateInfo,
		magFilter:     filters[k.mag],
		minFilter:     filters[k.min],
		mipmapMode:    vkSamplerMipmapModeNearest,
		addressModeU:  wrapModes[k.wrapS],
		addressModeV:  wrapModes[k.wrapT],
		addressModeW:  vkSamplerAddressModeClampToEdge,
		mipLodBias:    k.bias,
		maxAnisotropy: 1,
		compareOp:     vkCompareOpNever,
		maxLod:        lodClampNone,
		borderColor:   k.border,
	})
	if err != nil {
		return nil, d.check(err)
	}
	return &samplerState{handle: handle, id: d.newID()}, nil
}

// retireSamplers empties the sampler cache. A sampler that a recorded draw reads lives until the GPU
// ran that draw.
func (d *DeviceVulkan) retireSamplers() {
	for _, s := range d.samplers {
		handle := s.handle
		d.retiredSamplers++
		d.retire(s.used, 0, func() {
			d.dev.destroySampler(handle)
			d.retiredSamplers--
		})
	}
	clear(d.samplers)
}

// reserveSamplers makes room in the sampler cache for the samplers of one draw, so no sampler of the
// draw leaves the cache before the draw is recorded. A cache without the room loses all its samplers
// first.
func (d *DeviceVulkan) reserveSamplers() {
	if len(d.samplers)+2*maxTextureSlots > maxStateCache {
		d.retireSamplers()
	}
}

// samplerOf returns the sampler of s from the cache. The caller called reserveSamplers for the draw.
// The driver has a limit on the number of its samplers, which counts the ones that wait in the queue
// of retired objects, so the device waits for the GPU before it would pass that limit.
func (d *DeviceVulkan) samplerOf(s gpu3d.SamplerDesc) (*samplerState, error) {
	key, err := d.samplerKeyOf(s)
	if err != nil {
		return nil, err
	}
	if state, ok := d.samplers[key]; ok {
		return state, nil
	}
	// The blank sampler is one more.
	limit := int(min(d.dev.info.properties.limits.maxSamplerAllocationCount, 1<<30))
	if len(d.samplers)+d.retiredSamplers+2 > limit && d.retiredSamplers > 0 {
		if err := d.finish(); err != nil {
			return nil, err
		}
	}
	if count := len(d.samplers) + d.retiredSamplers + 1; count >= limit {
		return nil, fmt.Errorf("vulkan: the device has %d samplers, which is the limit of the driver", count)
	}
	state, err := d.newSampler(key)
	if err != nil {
		return nil, err
	}
	d.samplers[key] = state
	return state, nil
}
