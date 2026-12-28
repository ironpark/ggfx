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
)

// stencilRefBits is the bits of the SET_STENCIL_REF word: the front reference in bits 0 to 7 and the
// back reference in bits 8 to 15.
const stencilRefBits = 0xffff

// setStencilRef stores the reference word of SET_STENCIL_REF in the current sub-context.
func (d *Decoder) setStencilRef(args []uint32) error {
	if len(args) != 1 {
		return fmt.Errorf("virgl: got %d words, want 1", len(args))
	}
	if args[0]&^stencilRefBits != 0 {
		return fmt.Errorf("virgl: stencil reference word %#x has a bit above bit 15", args[0])
	}
	d.ctx.cur().stencilRef = args[0]
	return nil
}

// hasStencilBits reports whether a depth format holds stencil bits.
func hasStencilBits(format uint32) bool {
	return format == proto.FormatZ24UnormS8Uint || format == proto.FormatS8UintZ24Unorm
}

// depthStencilOf returns the gpu3d state of a DSA object and a SET_STENCIL_REF word. The depth write
// needs the depth test. Without S2 bit 0, the back face uses the front face and the front reference.
// The stencil test is off for a depth format without stencil bits. Direct3D 11 has one reference, one
// value mask, and one write mask, so two faces that differ in one of them are an error.
func depthStencilOf(d dsaObject, ref uint32, hasStencil bool) (gpu3d.DepthStencil, error) {
	front, back := d.stencil[0], d.stencil[1]
	if back.enabled && !front.enabled {
		return gpu3d.DepthStencil{}, errors.New("virgl: the back stencil test is on and the front one is off")
	}
	ds := gpu3d.DepthStencil{DepthTest: d.depthTest, DepthWrite: d.depthTest && d.depthWrite}
	if d.depthTest {
		ds.DepthFunc = d.depthFunc
	}
	if !front.enabled || !hasStencil {
		return ds, nil
	}
	frontRef, backRef := uint8(ref), uint8(ref>>8)
	if !back.enabled {
		back, backRef = front, frontRef
	}
	switch {
	case frontRef != backRef:
		return gpu3d.DepthStencil{}, fmt.Errorf(
			"virgl: the two stencil faces have the references %d and %d, and Direct3D 11 has one reference", frontRef, backRef)
	case front.valueMask != back.valueMask:
		return gpu3d.DepthStencil{}, fmt.Errorf(
			"virgl: the two stencil faces have the value masks %#x and %#x, and Direct3D 11 has one value mask", front.valueMask, back.valueMask)
	case front.writeMask != back.writeMask:
		return gpu3d.DepthStencil{}, fmt.Errorf(
			"virgl: the two stencil faces have the write masks %#x and %#x, and Direct3D 11 has one write mask", front.writeMask, back.writeMask)
	}
	ds.StencilTest = true
	ds.Front, ds.Back = front.gpu3d(), back.gpu3d()
	ds.ReadMask, ds.WriteMask, ds.StencilRef = front.valueMask, front.writeMask, frontRef
	return ds, nil
}

// gpu3d returns the function and the operations of the face.
func (f stencilFace) gpu3d() gpu3d.StencilFace {
	return gpu3d.StencilFace{Func: f.fn, FailOp: f.failOp, DepthFailOp: f.depthFailOp, PassOp: f.passOp}
}

// drawDepth returns the texture and the record of the depth surface handle of a draw. The texture is nil
// for a depth record. The surface must have the size of the color surface, whose bounds are color.
func (d *Decoder) drawDepth(handle uint32, color image.Rectangle) (gpu3d.Texture, *resource, error) {
	tex, res, err := d.depthSurface(handle)
	if err != nil {
		return nil, nil, err
	}
	if w, h := int(res.args.Width), int(res.args.Height); w != color.Dx() || h != color.Dy() {
		return nil, nil, fmt.Errorf("virgl: depth surface is %d x %d and the color surface is %d x %d, a draw needs equal sizes",
			w, h, color.Dx(), color.Dy())
	}
	return tex, res, nil
}

// depthStencil returns the depth and stencil state and the depth target of the draw. Both are zero
// without a depth surface, and also when the state turns on no test. A test needs a depth texture.
// The decoder does not give the polygon offset to Direct3D 11, so the depth test of triangles with the
// offset is an error. Without the depth test, the offset changes no pixel. The offset and the back stencil
// face do not apply to lines and points, so the decoder ignores them there.
func (st drawState) depthStencil(sub *subContext, topology gpu3d.Topology) (gpu3d.DepthStencil, gpu3d.Texture, error) {
	if st.depthRes == nil {
		return gpu3d.DepthStencil{}, nil, nil
	}
	format := st.depthRes.args.Format
	dsa := st.dsa
	if topology != gpu3d.TopologyTriangles {
		dsa.stencil[1].enabled = false
	}
	ds, err := depthStencilOf(dsa, sub.stencilRef, hasStencilBits(format))
	if err != nil {
		return gpu3d.DepthStencil{}, nil, err
	}
	if !ds.DepthTest && !ds.StencilTest {
		return gpu3d.DepthStencil{}, nil, nil
	}
	if ds.DepthTest && st.rs.offsetTri && topology == gpu3d.TopologyTriangles {
		return gpu3d.DepthStencil{}, nil, errors.New("virgl: polygon offset with the depth test is not supported")
	}
	if st.depth == nil {
		return gpu3d.DepthStencil{}, nil, fmt.Errorf("virgl: depth surface: resource %d: depth record of format %d has no GPU object",
			st.depthRes.args.Handle, format)
	}
	return ds, st.depth, nil
}
