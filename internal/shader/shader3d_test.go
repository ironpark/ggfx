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
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

func TestCompile3DVertexTextureRejected(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "sample_src0_direct",
			src: `
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = sample_src0(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`,
		},
		{
			name: "sample_src2_clamp_direct",
			src: `
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = sample_src2_clamp(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`,
		},
		{
			name: "src0_at_direct",
			src: `
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = src0_at(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`,
		},
		{
			name: "raw_textureLoad_ggfx_src0",
			src: `
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = textureLoad(ggfx_src0, vec2i(0, 0), 0);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`,
		},
		{
			name: "transitive_helper_called_from_vertex",
			src: `
fn helper_inner(uv: vec2f) -> vec4f {
	return sample_src1(uv);
}
fn helper_outer(uv: vec2f) -> vec4f {
	return helper_inner(uv);
}
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = helper_outer(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := shader.CompileUser3D([]byte(tc.src))
			if err == nil {
				t.Fatalf("CompileUser3D(%s) succeeded, want vertex texture rejection error", tc.name)
			}
			if !strings.Contains(err.Error(), "vertex stage cannot read source texture") {
				t.Fatalf("CompileUser3D(%s) err = %v, want message mentioning vertex stage cannot read source texture", tc.name, err)
			}
		})
	}
}

func TestCompile3DStageReachability(t *testing.T) {
	t.Run("fragment_only_user_uniform", func(t *testing.T) {
		prog, err := shader.CompileUser3D([]byte(`
struct U { tint: vec4f }
@group(1) @binding(0) var<uniform> u: U;

fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f {
	return v.color * u.tint;
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if prog.VertexReadsUserUniforms {
			t.Fatal("VertexReadsUserUniforms = true, want false for fragment-only uniform")
		}
		if prog.Descriptor().VertexReadsUserUniforms {
			t.Fatal("Descriptor().VertexReadsUserUniforms = true, want false")
		}
		if prog.FragmentReadsInternalUniforms {
			t.Fatal("FragmentReadsInternalUniforms = true, want false when fragment does not read internal uniforms")
		}
	})

	t.Run("vertex_direct_user_uniform", func(t *testing.T) {
		prog, err := shader.CompileUser3D([]byte(`
struct U { mvp: mat4x4f }
@group(1) @binding(0) var<uniform> u: U;

fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(u.mvp * vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f {
	return v.color;
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if !prog.VertexReadsUserUniforms || !prog.Descriptor().VertexReadsUserUniforms {
			t.Fatal("VertexReadsUserUniforms = false, want true")
		}
		if prog.FragmentReadsInternalUniforms {
			t.Fatal("FragmentReadsInternalUniforms = true, want false")
		}
	})

	t.Run("vertex_transitive_user_uniform", func(t *testing.T) {
		prog, err := shader.CompileUser3D([]byte(`
struct U { mvp: mat4x4f }
@group(1) @binding(0) var<uniform> u: U;

fn xform(p: vec3f) -> vec4f {
	return u.mvp * vec4f(p, 1.0);
}
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(xform(v.position), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f {
	return sample_src0(v.uv);
}
`))
		if err != nil {
			t.Fatal(err)
		}
		if !prog.VertexReadsUserUniforms || !prog.Descriptor().VertexReadsUserUniforms {
			t.Fatal("VertexReadsUserUniforms = false, want true for transitive vertex helper")
		}
		if !prog.FragmentReadsInternalUniforms {
			t.Fatal("FragmentReadsInternalUniforms = false, want true when fragment calls sample_src0")
		}
	})
}

func FuzzCompile3D(f *testing.F) {
	f.Add([]byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`))
	f.Add([]byte(`
struct U { mvp: mat4x4f, tint: vec4f }
@group(1) @binding(0) var<uniform> u: U;
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(u.mvp * vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f {
	if src0_has_texture() { return sample_src0(v.uv) * u.tint; }
	return v.color;
}
`))
	f.Add([]byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = sample_src0(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f { return v.color; }
`))
	f.Add([]byte(`@vertex fn bad() -> @builtin(position) vec4f { return vec4f(0.0); }`))

	targets := []graphicsdriver.ShaderTarget{
		{Language: graphicsdriver.ShaderLanguageMSL},
		{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50},
		{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330},
	}

	f.Fuzz(func(t *testing.T, src []byte) {
		if len(src) > 4096 {
			return
		}
		prog, err := shader.CompileUntrusted3D(src, 4)
		if err != nil {
			return
		}
		desc := prog.Descriptor()
		for _, target := range targets {
			_, _ = desc.Source.VertexStage(target)
			_, _ = desc.Source.FragmentStage(target)
		}
	})
}
