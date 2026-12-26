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
)

// Word count of CLEAR, and its buffer bits.
const (
	clearWords   = 8      // buffers, 4 color words, 2 depth words, and the stencil word
	clearDepth   = 1 << 0 // PIPE_CLEAR_DEPTH
	clearStencil = 1 << 1 // PIPE_CLEAR_STENCIL
	clearColor0  = 1 << 2 // PIPE_CLEAR_COLOR0
)

// clearCommand clears color 0 of the framebuffer when the color bit is set, and the depth and the
// stencil of the depth surface when their bits are set. The color values and the depth value are
// verified even when no surface is set. Each value and each surface is verified before the first
// clear, so a refused CLEAR clears nothing. A clear counts toward the draw limit of its submit, as a
// draw of zero vertices.
func (d *Decoder) clearCommand(args []uint32) error {
	if len(args) != clearWords {
		return fmt.Errorf("virgl: got %d words, want %d", len(args), clearWords)
	}
	if err := d.countDraw(0); err != nil {
		return err
	}
	p, err := d.planClear(args)
	if err != nil {
		return err
	}
	return p.run()
}

// clearPlan holds the verified parts of one CLEAR. A target is nil in three cases: CLEAR does not
// select its part, the framebuffer has no such surface, or the depth surface is a record without data.
type clearPlan struct {
	color       gpu3d.Texture
	colorHandle uint32
	colorValue  [4]float32

	depth       gpu3d.Texture
	depthHandle uint32
	depthValue  gpu3d.DepthStencilClear
}

// planClear verifies the words of CLEAR and finds its surfaces. words holds the buffers word, four color
// words, the depth as a float64 in two words with the low word first, and the stencil word. The stencil
// value is the low byte of its word.
func (d *Decoder) planClear(words []uint32) (clearPlan, error) {
	var p clearPlan
	buffers := words[0]
	fb := d.ctx.cur().framebuffer
	if buffers&clearColor0 != 0 {
		color, err := clearColorOf(words[1:5])
		if err != nil {
			return clearPlan{}, err
		}
		p.colorValue, p.colorHandle = color, fb.color
	}
	if buffers&(clearDepth|clearStencil) != 0 {
		p.depthValue = gpu3d.DepthStencilClear{
			Depth:   buffers&clearDepth != 0,
			Stencil: buffers&clearStencil != 0,
			S:       uint8(words[7]),
		}
		if p.depthValue.Depth {
			z, err := clearDepthOf(words[5], words[6])
			if err != nil {
				return clearPlan{}, err
			}
			p.depthValue.Z = z
		}
		p.depthHandle = fb.depth
	}
	if p.colorHandle != 0 {
		tex, _, err := d.colorSurface(p.colorHandle)
		if err != nil {
			return clearPlan{}, err
		}
		p.color = tex
	}
	if p.depthHandle != 0 {
		tex, _, err := d.depthSurface(p.depthHandle)
		if err != nil {
			return clearPlan{}, err
		}
		p.depth = tex
	}
	return p, nil
}

// run clears the targets of the plan: color 0 first, then the depth and the stencil.
func (p clearPlan) run() error {
	if p.color != nil {
		if err := p.color.Clear(p.colorValue); err != nil {
			return fmt.Errorf("virgl: SURFACE handle %d: clear: %w", p.colorHandle, err)
		}
	}
	if p.depth != nil {
		if err := p.depth.ClearDepthStencil(p.depthValue); err != nil {
			return fmt.Errorf("virgl: SURFACE handle %d: clear depth and stencil: %w", p.depthHandle, err)
		}
	}
	return nil
}

// clearDepthOf returns the depth of CLEAR from its low and high words. It fails for a value that is not
// finite or is outside 0 to 1.
func clearDepthOf(lo, hi uint32) (float32, error) {
	z := math.Float64frombits(uint64(hi)<<32 | uint64(lo))
	if math.IsNaN(z) || math.IsInf(z, 0) {
		return 0, fmt.Errorf("virgl: clear depth %g is not finite", z)
	}
	if z < 0 || z > 1 {
		return 0, fmt.Errorf("virgl: clear depth %g is outside 0 to 1", z)
	}
	return float32(z), nil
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
	if err := verifySurfaceLayer(handle, surf); err != nil {
		return nil, nil, err
	}
	if _, ok := colorFormat(surf.format); !ok {
		return nil, nil, fmt.Errorf("virgl: SURFACE handle %d: resource %d: format %d is not a render target format",
			handle, surf.resource, surf.format)
	}
	if err := verifySurfaceFormat(handle, surf, res); err != nil {
		return nil, nil, err
	}
	return tex, res, nil
}

// depthSurface returns the texture and the resource record of the depth surface handle. The texture is
// nil for a depth record. The surface must name level 0 and layer 0 of a depth resource, and its format
// must equal the format of that resource.
func (d *Decoder) depthSurface(handle uint32) (gpu3d.Texture, *resource, error) {
	surf, err := d.ctx.cur().surface(handle)
	if err != nil {
		return nil, nil, err
	}
	tex, res, err := d.res.depthResource(surf.resource)
	if err != nil {
		return nil, nil, err
	}
	if err := verifySurfaceLayer(handle, surf); err != nil {
		return nil, nil, err
	}
	if err := verifySurfaceFormat(handle, surf, res); err != nil {
		return nil, nil, err
	}
	return tex, res, nil
}

// verifySurfaceLayer fails unless the surface names level 0 and layer 0.
func verifySurfaceLayer(handle uint32, surf surfaceObject) error {
	if surf.level != 0 {
		return fmt.Errorf("virgl: SURFACE handle %d: resource %d: level %d, want 0", handle, surf.resource, surf.level)
	}
	if surf.layers != 0 {
		return fmt.Errorf("virgl: SURFACE handle %d: resource %d: layers %d, want 0", handle, surf.resource, surf.layers)
	}
	return nil
}

// verifySurfaceFormat fails unless the format of the surface equals the format of its resource.
func verifySurfaceFormat(handle uint32, surf surfaceObject, res *resource) error {
	if surf.format != res.args.Format {
		return fmt.Errorf("virgl: SURFACE handle %d: resource %d: format %d does not match the resource format %d",
			handle, surf.resource, surf.format, res.args.Format)
	}
	return nil
}
