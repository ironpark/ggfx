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

	"github.com/ironpark/ggfx/internal/gpu3d"
)

// Word count of CLEAR, and the buffer bit that clears color 0.
const (
	clearWords  = 8      // buffers, 4 color words, 2 depth words, and the stencil word
	clearColor0 = 1 << 2 // PIPE_CLEAR_COLOR0
)

// clearCommand clears color 0 of the framebuffer when the color bit is set. The depth and stencil
// words are ignored. The color values are verified even when no color surface is set. A clear
// counts toward the draw limit of its submit, as a draw of zero vertices.
func (d *Decoder) clearCommand(args []uint32) error {
	if len(args) != clearWords {
		return fmt.Errorf("virgl: got %d words, want %d", len(args), clearWords)
	}
	if err := d.countDraw(0); err != nil {
		return err
	}
	if args[0]&clearColor0 == 0 {
		return nil
	}
	color, err := clearColorOf(args[1:5])
	if err != nil {
		return err
	}
	handle := d.ctx.cur().framebuffer.color
	if handle == 0 {
		return nil
	}
	tex, _, err := d.colorSurface(handle)
	if err != nil {
		return err
	}
	if err := tex.Clear(color); err != nil {
		return fmt.Errorf("virgl: SURFACE handle %d: clear: %w", handle, err)
	}
	return nil
}

// clearColorOf returns the four color values of CLEAR. It fails for a value that is not finite.
func clearColorOf(words []uint32) ([4]float32, error) {
	if err := verifyFinite(words); err != nil {
		return [4]float32{}, err
	}
	var c [4]float32
	for i, w := range words {
		c[i] = math.Float32frombits(w)
	}
	return c, nil
}

// colorSurface returns the texture and the resource record of the surface handle. The surface must
// name level 0 and layer 0 of a color resource, and its format must equal the format of that resource.
func (d *Decoder) colorSurface(handle uint32) (gpu3d.Texture, *resource, error) {
	surf, err := d.ctx.cur().surface(handle)
	if err != nil {
		return nil, nil, err
	}
	tex, res, err := d.res.colorTexture(surf.resource)
	if err != nil {
		return nil, nil, err
	}
	if surf.level != 0 {
		return nil, nil, fmt.Errorf("virgl: SURFACE handle %d: resource %d: level %d, want 0",
			handle, surf.resource, surf.level)
	}
	if surf.layers != 0 {
		return nil, nil, fmt.Errorf("virgl: SURFACE handle %d: resource %d: layers %d, want 0",
			handle, surf.resource, surf.layers)
	}
	if _, ok := colorFormat(surf.format); !ok {
		return nil, nil, fmt.Errorf("virgl: SURFACE handle %d: resource %d: format %d is not a render target format",
			handle, surf.resource, surf.format)
	}
	if surf.format != res.args.Format {
		return nil, nil, fmt.Errorf("virgl: SURFACE handle %d: resource %d: format %d does not match the resource format %d",
			handle, surf.resource, surf.format, res.args.Format)
	}
	return tex, res, nil
}
