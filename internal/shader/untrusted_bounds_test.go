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

package shader_test

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// untrustedLoadSrc reads source texture 0 only through textureLoad, so that every image query in
// its translation comes from a bounds check.
const untrustedLoadSrc = `fn fragment(v: Vertex) -> vec4f {
	return src0_unsafe_at(v.position.xy) + textureLoad(ggfx_src0, vec2i(v.position.yx), 0);
}`

const untrustedLoadSrc3D = `
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color * src0_unsafe_at(v.uv); }
`

var (
	targetMSL     = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageMSL}
	targetHLSL    = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50}
	targetGLSL330 = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330}
	targetGLSL430 = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageGLSL, Version: 430}
	targetGLES300 = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageGLSLES, Version: 300}
	targetSPIRV   = graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageSPIRV, Version: 10}
)

func compileTrustedAndUntrusted(t *testing.T, is3D bool) (trusted, untrusted *shader.Program) {
	t.Helper()
	var err error
	if is3D {
		trusted, err = shader.CompileUser3D([]byte(untrustedLoadSrc3D))
		if err != nil {
			t.Fatalf("CompileUser3D: %v", err)
		}
		untrusted, err = shader.CompileUntrusted3D([]byte(untrustedLoadSrc3D), graphics.ShaderSrcImageCount)
		if err != nil {
			t.Fatalf("CompileUntrusted3D: %v", err)
		}
		return trusted, untrusted
	}
	trusted, err = shader.CompileUser([]byte(untrustedLoadSrc))
	if err != nil {
		t.Fatalf("CompileUser: %v", err)
	}
	untrusted, err = shader.CompileUntrusted([]byte(untrustedLoadSrc), graphics.ShaderSrcImageCount)
	if err != nil {
		t.Fatalf("CompileUntrusted: %v", err)
	}
	return trusted, untrusted
}

func fragmentCode(t *testing.T, p *shader.Program, target graphicsdriver.ShaderTarget) []byte {
	t.Helper()
	code, err := p.FragmentStage(target)
	if err != nil {
		t.Fatalf("FragmentStage(%v): %v", target, err)
	}
	return code.Code
}

// spirvOpcodeCount counts the instructions with opcode op in a SPIR-V module.
func spirvOpcodeCount(t *testing.T, code []byte, op uint16) int {
	t.Helper()
	if len(code)%4 != 0 || len(code) < 20 {
		t.Fatalf("SPIR-V module is %d bytes", len(code))
	}
	var n int
	for i := 20; i < len(code); {
		word := binary.LittleEndian.Uint32(code[i:])
		count := int(word >> 16)
		if count == 0 || i+4*count > len(code) {
			t.Fatalf("malformed SPIR-V instruction at byte %d", i)
		}
		if uint16(word) == op {
			n++
		}
		i += 4 * count
	}
	return n
}

const (
	spirvOpImageQuerySizeLod = 103
	spirvOpImageQueryLevels  = 106
)

// TestUntrustedImageLoadBoundsCheckedMSL checks that an untrusted shader's textureLoad is guarded
// by a level and size check in MSL, and a trusted one is not.
func TestUntrustedImageLoadBoundsCheckedMSL(t *testing.T) {
	for _, is3D := range []bool{false, true} {
		trusted, untrusted := compileTrustedAndUntrusted(t, is3D)
		tc, uc := string(fragmentCode(t, trusted, targetMSL)), string(fragmentCode(t, untrusted, targetMSL))
		for _, check := range []string{"get_num_mip_levels()", "get_width(", "get_height("} {
			if strings.Contains(tc, check) {
				t.Errorf("is3D=%t: trusted MSL contains %q, want an unchecked load:\n%s", is3D, check, tc)
			}
			if !strings.Contains(uc, check) {
				t.Errorf("is3D=%t: untrusted MSL lacks %q, want a bounds-checked load:\n%s", is3D, check, uc)
			}
		}
		// The coordinates are compared as unsigned, so a negative one fails the check too.
		if !strings.Contains(uc, "metal::uint2(") {
			t.Errorf("is3D=%t: untrusted MSL does not compare the coordinates as uint2:\n%s", is3D, uc)
		}
	}
}

// TestUntrustedImageLoadBoundsCheckedSPIRV checks that an untrusted shader's textureLoad is
// guarded by OpImageQueryLevels and OpImageQuerySizeLod in SPIR-V, and a trusted one is not.
func TestUntrustedImageLoadBoundsCheckedSPIRV(t *testing.T) {
	for _, is3D := range []bool{false, true} {
		trusted, untrusted := compileTrustedAndUntrusted(t, is3D)
		tc, uc := fragmentCode(t, trusted, targetSPIRV), fragmentCode(t, untrusted, targetSPIRV)
		for _, op := range []uint16{spirvOpImageQueryLevels, spirvOpImageQuerySizeLod} {
			if n := spirvOpcodeCount(t, tc, op); n != 0 {
				t.Errorf("is3D=%t: trusted SPIR-V has %d instructions with opcode %d, want 0", is3D, n, op)
			}
			if n := spirvOpcodeCount(t, uc, op); n == 0 {
				t.Errorf("is3D=%t: untrusted SPIR-V has no instruction with opcode %d, want a bounds-checked load", is3D, op)
			}
		}
	}
}

// TestUntrustedImageLoadBoundsCheckedGLSL checks that an untrusted shader's texelFetch is clamped
// into bounds on desktop GLSL 4.30, and that GLSL 3.30 and GLSL ES 3.00, which cannot query a
// texture's level count without an extension, still translate it, unchecked as for a trusted
// shader.
func TestUntrustedImageLoadBoundsCheckedGLSL(t *testing.T) {
	for _, is3D := range []bool{false, true} {
		trusted, untrusted := compileTrustedAndUntrusted(t, is3D)

		tc, uc := string(fragmentCode(t, trusted, targetGLSL430)), string(fragmentCode(t, untrusted, targetGLSL430))
		for _, check := range []string{"textureQueryLevels(", "_clamped_lod", "textureSize("} {
			if strings.Contains(tc, check) {
				t.Errorf("is3D=%t: trusted GLSL 4.30 contains %q, want an unchecked load:\n%s", is3D, check, tc)
			}
			if !strings.Contains(uc, check) {
				t.Errorf("is3D=%t: untrusted GLSL 4.30 lacks %q, want a clamped load:\n%s", is3D, check, uc)
			}
		}

		for _, target := range []graphicsdriver.ShaderTarget{targetGLSL330, targetGLES300} {
			tc, uc := fragmentCode(t, trusted, target), fragmentCode(t, untrusted, target)
			if !bytes.Equal(tc, uc) {
				t.Errorf("is3D=%t: untrusted %v differs from trusted, want both unchecked:\ntrusted:\n%s\nuntrusted:\n%s", is3D, target, tc, uc)
			}
			if bytes.Contains(uc, []byte("texture_query_levels")) {
				t.Errorf("is3D=%t: untrusted %v requires GL_ARB_texture_query_levels:\n%s", is3D, target, uc)
			}
		}
	}
}

// TestUntrustedImageLoadHLSLUnchanged pins that HLSL output does not depend on trust: naga's HLSL
// writer emits no code for any ImageLoad policy, because Direct3D returns zero for an
// out-of-bounds Load.
func TestUntrustedImageLoadHLSLUnchanged(t *testing.T) {
	for _, is3D := range []bool{false, true} {
		trusted, untrusted := compileTrustedAndUntrusted(t, is3D)
		if tc, uc := fragmentCode(t, trusted, targetHLSL), fragmentCode(t, untrusted, targetHLSL); !bytes.Equal(tc, uc) {
			t.Errorf("is3D=%t: untrusted HLSL differs from trusted:\ntrusted:\n%s\nuntrusted:\n%s", is3D, tc, uc)
		}
	}
}

// TestUntrustedVertexStage checks that the 2D vertex stage, the prelude's own code shared by every
// program, is the same for trusted and untrusted programs, and that an untrusted 3D program's own
// vertex stage still translates for every target.
func TestUntrustedVertexStage(t *testing.T) {
	targets := []graphicsdriver.ShaderTarget{targetMSL, targetHLSL, targetGLSL330, targetGLSL430, targetGLES300, targetSPIRV}

	trusted, untrusted := compileTrustedAndUntrusted(t, false)
	for _, target := range targets {
		tc, err := trusted.VertexStage(target)
		if err != nil {
			t.Fatalf("trusted VertexStage(%v): %v", target, err)
		}
		uc, err := untrusted.VertexStage(target)
		if err != nil {
			t.Fatalf("untrusted VertexStage(%v): %v", target, err)
		}
		if !bytes.Equal(tc.Code, uc.Code) {
			t.Errorf("untrusted 2D vertex stage for %v differs from trusted", target)
		}
	}

	_, untrusted3D := compileTrustedAndUntrusted(t, true)
	for _, target := range targets {
		if _, err := untrusted3D.VertexStage(target); err != nil {
			t.Errorf("untrusted 3D VertexStage(%v): %v", target, err)
		}
	}
}
