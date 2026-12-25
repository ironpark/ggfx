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

package tgsi

import (
	"fmt"
	"slices"
	"strings"
)

// MaxSamplerUnits is the number of sampler units of one stage. SAMP and SVIEW indexes are below it.
const MaxSamplerUnits = 16

// Swizzle selects the source of each component of a sampled value, in r, g, b, a order. The values
// 0 to 3 select r to a of the texel. SwizzleZero gives 0, and SwizzleOne gives 1. These numbers are
// the swizzle numbers of a virgl sampler view.
type Swizzle [4]uint8

// The swizzle values that give a constant.
const (
	SwizzleZero = 4
	SwizzleOne  = 5
)

// IdentitySwizzle keeps each component of a sampled value.
var IdentitySwizzle = Swizzle{0, 1, 2, 3}

// TextureBinding returns the WGSL binding of the texture of sampler unit u in group 0.
func TextureBinding(u int) uint32 { return uint32(1 + 2*u) }

// SamplerBinding returns the WGSL binding of the sampler of sampler unit u in group 0.
func SamplerBinding(u int) uint32 { return uint32(2 + 2*u) }

// SamplerUnits returns the indexes of the SAMP registers of s in increasing order. A draw binds a
// sampler view and a sampler state at each of these units.
func SamplerUnits(s *Shader) []int {
	var units []int
	for _, d := range s.Decls {
		if d.File != FileSamp {
			continue
		}
		for u := d.First; u <= d.Last; u++ {
			units = append(units, u)
		}
	}
	slices.Sort(units)
	return units
}

// declaredView returns the SVIEW declaration of unit u, and false when there is none.
func declaredView(s *Shader, u int) (Decl, bool) {
	for _, d := range s.Decls {
		if d.File == FileSview && d.First <= u && u <= d.Last {
			return d, true
		}
	}
	return Decl{}, false
}

// validateSamplers refuses a sampler or a view that the WGSL text cannot express: an index of 16 or
// more, a view that is not 2D with FLOAT texels, a sampler without a view, a texture instruction of
// another target, and TXB in a vertex shader. It also refuses a bad list of view swizzles.
func validateSamplers(s *Shader, views []Swizzle) error {
	for _, d := range s.Decls {
		if (d.File == FileSamp || d.File == FileSview) && d.Last >= MaxSamplerUnits {
			return fmt.Errorf("tgsi: %s[%d] is above %d", d.File, d.Last, MaxSamplerUnits-1)
		}
		if d.File != FileSview {
			continue
		}
		if d.Target != "2D" {
			return fmt.Errorf("tgsi: SVIEW[%d] has target %s, only 2D is supported", d.First, d.Target)
		}
		if d.Return != "FLOAT" {
			return fmt.Errorf("tgsi: SVIEW[%d] has return type %s, only FLOAT is supported", d.First, d.Return)
		}
	}
	for _, u := range SamplerUnits(s) {
		if _, ok := declaredView(s, u); !ok {
			return fmt.Errorf("tgsi: SAMP[%d] has no SVIEW[%d] declaration", u, u)
		}
	}
	for _, in := range s.Code {
		if !textureOps[in.Op] {
			continue
		}
		if in.Target != "2D" {
			return fmt.Errorf("tgsi: %s target %s is not supported, only 2D", in.Op, in.Target)
		}
		if in.Op == "TXB" && s.Vertex {
			return fmt.Errorf("tgsi: TXB is not supported in a vertex shader")
		}
	}
	if len(views) > MaxSamplerUnits {
		return fmt.Errorf("tgsi: %d view swizzles, the limit is %d", len(views), MaxSamplerUnits)
	}
	for u, sw := range views {
		for _, c := range sw {
			if c > SwizzleOne {
				return fmt.Errorf("tgsi: swizzle of unit %d has component %d, the limit is %d", u, c, SwizzleOne)
			}
		}
	}
	return nil
}

// samplerText declares the texture and the sampler of each sampler unit of s.
func samplerText(s *Shader) string {
	var b strings.Builder
	for _, u := range SamplerUnits(s) {
		fmt.Fprintf(&b, "@group(0) @binding(%d) var tex%d: texture_2d<f32>;\n", TextureBinding(u), u)
		fmt.Fprintf(&b, "@group(0) @binding(%d) var samp%d: sampler;\n", SamplerBinding(u), u)
	}
	return b.String()
}

// viewSwizzle returns the swizzle of unit u. A unit without an entry in views keeps each component.
func viewSwizzle(views []Swizzle, u int) Swizzle {
	if u < len(views) {
		return views[u]
	}
	return IdentitySwizzle
}

// textureExpr returns the WGSL sample of a texture instruction with the coordinate operand coord. A
// fragment shader samples with the derivatives of the coordinates, and TXB adds the bias in w. When
// level0 is true, the sample reads level 0 and TXB ignores the bias. A vertex shader has no
// derivatives. Inside a loop, the HLSL compiler refuses a sample with derivatives when the number of
// iterations can differ between pixels. Level 0 differs from the derivatives only when the minifying
// and the magnifying filters differ, because each view has one level.
func textureExpr(in Inst, level0 bool, coord string) string {
	tex, samp := fmt.Sprintf("tex%d", in.Unit), fmt.Sprintf("samp%d", in.Unit)
	switch {
	case level0:
		return fmt.Sprintf("textureSampleLevel(%s, %s, %s.xy, 0.0)", tex, samp, coord)
	case in.Op == "TXB":
		return fmt.Sprintf("textureSampleBias(%s, %s, %s.xy, %s.w)", tex, samp, coord, coord)
	}
	return fmt.Sprintf("textureSample(%s, %s, %s.xy)", tex, samp, coord)
}

// swizzleLine writes the statement that applies the swizzle sw to the sampled value in f. The
// identity writes nothing.
func swizzleLine(sw Swizzle) string {
	if sw == IdentitySwizzle {
		return ""
	}
	parts := make([]string, 4)
	for i, c := range sw {
		switch c {
		case SwizzleZero:
			parts[i] = "0.0"
		case SwizzleOne:
			parts[i] = "1.0"
		default:
			parts[i] = "f." + string("xyzw"[c])
		}
	}
	return "  f = vec4<f32>(" + strings.Join(parts, ", ") + ");\n"
}
