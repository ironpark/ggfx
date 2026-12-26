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

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// maxDrawInstances is the largest instance count of one draw. It is also the largest divisor that a
// draw passes on, because each larger divisor reads element 0 for each instance of a draw.
const maxDrawInstances = 1 << 16

// vertexInput is the layout of a vertex element and the type of the values that the vertex shader reads.
type vertexInput struct {
	format gpu3d.Format   // the layout in the vertex buffer
	typ    tgsi.InputType // the type of the values before the shader converts them
}

// vertexFormats maps each virgl vertex format that the decoder draws to its input. The README of
// testdata/limited lists the format number of each GL attribute form that vformats.stream records.
// Format 53 holds 2 unsigned shorts that are not normalized, so the shader gets 3 as 3.0. Direct3D 11
// has no scaled format, so the input layout reads integers and the shader converts them.
var vertexFormats = map[uint32]vertexInput{
	proto.FormatR32Float:          {gpu3d.FormatR32F, tgsi.InputFloat},
	proto.FormatR32G32Float:       {gpu3d.FormatRG32F, tgsi.InputFloat},
	proto.FormatR32G32B32Float:    {gpu3d.FormatRGB32F, tgsi.InputFloat},
	proto.FormatR32G32B32A32Float: {gpu3d.FormatRGBA32F, tgsi.InputFloat},
	proto.FormatR8G8B8A8Unorm:     {gpu3d.FormatRGBA8Vertex, tgsi.InputFloat},
	proto.FormatR16G16Uscaled:     {gpu3d.FormatRG16Uint, tgsi.InputUint},
}

// vertexFormat returns the input of a virgl vertex format. It returns false for any other number.
func vertexFormat(f uint32) (vertexInput, bool) {
	in, ok := vertexFormats[f]
	return in, ok
}

// attributeDivisor returns the divisor of the attribute of an element. A draw has at most
// maxDrawInstances instances, so a larger divisor reads element 0 for each instance, as
// maxDrawInstances does.
func attributeDivisor(d uint32) int {
	return int(min(d, maxDrawInstances))
}

// verifyInputs refuses a vertex shader that reads an IN register without a vertex element. IN[r] reads
// element r. Direct3D refuses the input layout of such a pair with E_INVALIDARG, so the decoder gives
// the reason first. That happens when CREATE_OBJECT refuses an elements object and a previous object
// stays bound.
func verifyInputs(vs *tgsi.Shader, elems int) error {
	for _, d := range vs.Decls {
		if d.File != tgsi.FileIn || d.Last < elems {
			continue
		}
		noun := "elements"
		if elems == 1 {
			noun = "element"
		}
		return fmt.Errorf("virgl: the vertex shader reads IN[%d], and the vertex elements object has %d %s", d.Last, elems, noun)
	}
	return nil
}
