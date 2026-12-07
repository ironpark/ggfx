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
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

const spirvMagicWord uint32 = 0x07230203

var compile2DTargets = []graphicsdriver.ShaderTarget{
	{Language: graphicsdriver.ShaderLanguageMSL},
	{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50},
	{Language: graphicsdriver.ShaderLanguageGLSL, Version: 330},
	{Language: graphicsdriver.ShaderLanguageGLSLES, Version: 300},
	{Language: graphicsdriver.ShaderLanguageSPIRV, Version: 10},
}

var positiveCompile2DSeeds = []struct {
	name string
	src  string
}{
	{
		name: "minimal_color",
		src: `fn fragment(v: Vertex) -> vec4f {
	return v.color;
}`,
	},
	{
		name: "constant_output",
		src: `fn fragment(v: Vertex) -> vec4f {
	return vec4f(0.25, 0.5, 0.75, 1.0);
}`,
	},
	{
		name: "unsafe_src0",
		src: `fn fragment(v: Vertex) -> vec4f {
	return src0_unsafe_at(v.src_pos) * v.color;
}`,
	},
	{
		name: "all_four_textures",
		src: `fn fragment(v: Vertex) -> vec4f {
	let c0 = src0_at(v.src_pos);
	let c1 = src1_at(v.src_pos);
	let c2 = src2_at(v.src_pos);
	let c3 = src3_at(v.src_pos);
	let f1 = src1_at_from_src0(v.src_pos);
	let f2 = src2_unsafe_at_from_src0(v.src_pos);
	let f3 = src3_at_from_src0(v.src_pos);
	return (c0 + c1 + c2 + c3 + f1 + f2 + f3) * 0.125;
}`,
	},
	{
		name: "region_size_and_front_facing",
		src: `fn fragment(v: Vertex) -> vec4f {
	let d0 = dst_origin();
	let ds = dst_size();
	let dt = dst_texture_size();
	let s0o = src0_origin();
	let s0s = src0_size();
	let s0t = src_texture_size();
	let s3t = src3_texture_size();
	let uv = (v.position.xy - d0) / max(ds, vec2f(1.0));
	let face = select(0.5, 1.0, front_facing());
	return vec4f(uv, (s0o.x + s0s.y + s0t.x + s3t.y) / max(dt.x, 1.0), face);
}`,
	},
	{
		name: "rich_user_uniform_struct",
		src: `struct Inner {
	gain: f32,
	offset: vec2f,
	flags: u32,
}
struct Uniforms {
	scalar_f: f32,
	scalar_i: i32,
	scalar_u: u32,
	tint: vec4f,
	m2: mat2x2f,
	m3: mat3x3f,
	m4: mat4x4f,
	palette: array<vec4f, 4>,
	inner: Inner,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	let idx = clamp(u.scalar_i, 0, 3);
	let p = u.m2 * v.src_pos;
	let q = u.m3 * vec3f(p, u.scalar_f);
	let r = u.m4 * vec4f(q, 1.0);
	let col = u.palette[idx] * u.tint * u.inner.gain;
	return col + r * f32(u.scalar_u + u.inner.flags) * 0.001 + vec4f(u.inner.offset, 0.0, 0.0);
}`,
	},
	{
		name: "non_struct_array_uniform",
		src: `@group(1) @binding(0) var<uniform> weights: array<vec4f, 8>;

fn fragment(v: Vertex) -> vec4f {
	let i = u32(clamp(v.custom.x, 0.0, 7.0));
	return src0_unsafe_at(v.src_pos) * weights[i];
}`,
	},
	{
		name: "dynamic_internal_uniform_index",
		src: `@group(1) @binding(0) var<uniform> idx: i32;

fn fragment(v: Vertex) -> vec4f {
	let k = clamp(idx, 0, 3);
	let o = ggfx_internal.src_origins[k].xy;
	let s = ggfx_internal.src_sizes[k].xy;
	return vec4f(o, s);
}`,
	},
	{
		name: "whole_block_internal_load",
		src: `fn fragment(v: Vertex) -> vec4f {
	let blk = ggfx_internal;
	return vec4f(blk.dst_origin, blk.dst_size);
}`,
	},
	{
		name: "unused_helper_compaction",
		src: `fn unused_helper() -> vec4f {
	return vec4f(dst_origin(), src0_origin());
}
fn fragment(v: Vertex) -> vec4f {
	return v.color * v.custom;
}`,
	},
	{
		name: "transitive_helper_control_flow_private",
		src: `var<private> acc: vec4f;

fn sample_chain(pos: vec2f, mode: i32) -> vec4f {
	switch mode {
		case 0: { return src0_at(pos); }
		case 1: { return src1_at(pos); }
		default: { return vec4f(dst_size(), 0.0, 1.0); }
	}
}

fn fragment(v: Vertex) -> vec4f {
	acc = vec4f(0.0);
	for (var i = 0; i < 3; i = i + 1) {
		acc = acc + sample_chain(v.src_pos + vec2f(f32(i), 0.0), i);
	}
	return acc * 0.333;
}`,
	},
	{
		name: "builtin_linear_repeat",
		src:  string(builtinshader.ShaderSource(builtinshader.FilterLinear, builtinshader.AddressRepeat)),
	},
	{
		name: "builtin_pixelated_clamp",
		src:  string(builtinshader.ShaderSource(builtinshader.FilterPixelated, builtinshader.AddressClampToZero)),
	},
	{
		name: "builtin_nearest_unsafe",
		src:  string(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe)),
	},
}

var negativeCompile2DSeeds = []string{
	// Negative seeds: syntax error, type mismatch, Kage-like input, forbidden bindings, limits.
	`fn fragment(v: Vertex) -> vec4f { return v.color }`,
	`fn fragment(v: Vertex) -> vec4f { return v.src_pos; }`,
	`func Fragment(dstPos vec4, srcPos vec2, color vec4) vec4 { return imageSrc0At(srcPos) }`,
	`@fragment fn bad(@location(0) p: vec2f) -> @location(0) vec4f { return vec4f(p, 0.0, 1.0); }`,
	`@group(0) @binding(0) var<uniform> clash: vec4f;
fn fragment(v: Vertex) -> vec4f { return clash; }`,
	`@group(1) @binding(0) var<storage> buf: array<vec4f>;
fn fragment(v: Vertex) -> vec4f { return buf[0]; }`,
	`@group(1) @binding(0) var<uniform> too_big: array<vec4f, 1025>;
fn fragment(v: Vertex) -> vec4f { return too_big[0]; }`,
	``,
}

func TestCompile2DSeedsValid(t *testing.T) {
	for i, tc := range positiveCompile2DSeeds {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := shader.CompileUntrusted([]byte(tc.src), 4)
			if err != nil {
				t.Fatalf("positive seed %q failed to compile: %v", tc.name, err)
			}
			checkCompiled2DProgramInvariants(t, prog, uint64(i+1)*0x9e3779b97f4a7c15, true)
		})
	}
}

func FuzzCompile2D(f *testing.F) {
	seedIdx := 0
	for _, s := range positiveCompile2DSeeds {
		seedIdx++
		f.Add([]byte(s.src), uint64(seedIdx)*0x9e3779b97f4a7c15)
	}
	for _, s := range negativeCompile2DSeeds {
		seedIdx++
		f.Add([]byte(s), uint64(seedIdx)*0x9e3779b97f4a7c15)
	}
	f.Add([]byte{0x00, 0xff, 0xfe, 0x7f, '\n', '{', '}'}, uint64(0xdeadbeefcafebabe))

	f.Fuzz(func(t *testing.T, src []byte, uSeed uint64) {
		if len(src) > 4096 {
			return
		}
		prog, err := shader.CompileUntrusted(src, 4)
		if err != nil {
			return
		}

		checkCompiled2DProgramInvariants(t, prog, uSeed, false)
	})
}

func checkCompiled2DProgramInvariants(t *testing.T, prog *shader.Program, uSeed uint64, requireFragmentSuccess bool) {
	t.Helper()

	if prog.Is3D {
		t.Fatalf("2D program has Is3D = true, want false")
	}
	if prog.VertexReadsUserUniforms {
		t.Fatalf("2D program has VertexReadsUserUniforms = true, want false")
	}
	if prog.TextureCount != 4 {
		t.Fatalf("TextureCount = %d, want 4", prog.TextureCount)
	}
	if prog.UniformDwordCount < 0 || prog.UniformDwordCount > shader.MaxUntrustedUserUniformDwords {
		t.Fatalf("UniformDwordCount = %d, want in [0, %d]", prog.UniformDwordCount, shader.MaxUntrustedUserUniformDwords)
	}
	if prog.UniformDwordCount == 0 && len(prog.Uniforms) != 0 {
		t.Fatalf("UniformDwordCount = 0, but len(Uniforms) = %d", len(prog.Uniforms))
	}

	seenSlots := make([]bool, prog.UniformDwordCount)
	for _, u := range prog.Uniforms {
		if len(u.Slots) != len(u.Kinds) {
			t.Fatalf("uniform %q: len(Slots) = %d != len(Kinds) = %d", u.Name, len(u.Slots), len(u.Kinds))
		}
		for _, slot := range u.Slots {
			if slot < 0 || slot >= prog.UniformDwordCount {
				t.Fatalf("uniform %q: slot %d out of bounds [0, %d)", u.Name, slot, prog.UniformDwordCount)
			}
			if seenSlots[slot] {
				t.Fatalf("uniform %q: overlapping dword slot %d", u.Name, slot)
			}
			seenSlots[slot] = true
		}
	}

	desc := prog.Descriptor()
	if desc.Is3D != prog.Is3D ||
		desc.VertexReadsUserUniforms != prog.VertexReadsUserUniforms ||
		desc.UniformDwordCount != prog.UniformDwordCount ||
		desc.TextureCount != prog.TextureCount {
		t.Fatalf("Descriptor metadata mismatch: desc=%+v prog=(Is3D=%v, VertexReadsUserUniforms=%v, UniformDwordCount=%d, TextureCount=%d)",
			desc, prog.Is3D, prog.VertexReadsUserUniforms, prog.UniformDwordCount, prog.TextureCount)
	}

	for _, target := range compile2DTargets {
		vs, err := desc.Source.VertexStage(target)
		if err != nil {
			t.Fatalf("VertexStage(%+v) failed: %v", target, err)
		}
		checkShaderStageOutput(t, "VertexStage", target, vs)

		fs, err := desc.Source.FragmentStage(target)
		if err != nil {
			if requireFragmentSuccess {
				t.Fatalf("FragmentStage(%+v) failed: %v", target, err)
			}
			continue
		}
		checkShaderStageOutput(t, "FragmentStage", target, fs)
	}

	checkFilterInternalUniformsInvariants(t, prog, uSeed)
}

func checkShaderStageOutput(t *testing.T, stage string, target graphicsdriver.ShaderTarget, out graphicsdriver.ShaderStageCode) {
	t.Helper()
	if len(out.Code) == 0 {
		t.Fatalf("%s(%+v) returned empty code", stage, target)
	}
	if out.EntryPoint == "" {
		t.Fatalf("%s(%+v) returned empty entry point", stage, target)
	}
	if target.Language == graphicsdriver.ShaderLanguageSPIRV {
		if len(out.Code) < 4 || len(out.Code)%4 != 0 {
			t.Fatalf("%s(%+v) returned invalid SPIR-V length %d", stage, target, len(out.Code))
		}
		if magic := binary.LittleEndian.Uint32(out.Code[:4]); magic != spirvMagicWord {
			t.Fatalf("%s(%+v) SPIR-V magic = 0x%08x, want 0x%08x", stage, target, magic, spirvMagicWord)
		}
	}
}

func checkFilterInternalUniformsInvariants(t *testing.T, prog *shader.Program, uSeed uint64) {
	t.Helper()

	layout := shader.InternalUniforms(prog.TextureCount)
	if layout.DwordCount != 72 {
		t.Fatalf("InternalUniforms(%d).DwordCount = %d, want 72", prog.TextureCount, layout.DwordCount)
	}

	// Probe which dwords are reachable by filtering an all-1s vector.
	probe := make([]uint32, layout.DwordCount)
	for i := range probe {
		probe[i] = 0xFFFFFFFF
	}
	prog.FilterInternalUniforms(probe)
	for i, v := range probe {
		if v != 0 && v != 0xFFFFFFFF {
			t.Fatalf("dword %d: FilterInternalUniforms(0xFFFFFFFF) = 0x%08x, want 0 or 0xFFFFFFFF", i, v)
		}
	}

	// The 2D vertex entry point always reads the projection matrix.
	for i := layout.Projection; i < layout.DwordCount; i++ {
		if probe[i] == 0 {
			t.Fatalf("projection dword %d was masked out", i)
		}
	}

	// Reachability summary flags must match the effective dword mask.
	if got := anyNonZeroU32(probe[layout.DstOrigin:layout.SrcTextureSizes]); got != prog.ReadsDstRegion {
		t.Fatalf("ReadsDstRegion = %v, but mask reports %v", prog.ReadsDstRegion, got)
	}
	if got := anyNonZeroU32(probe[layout.SrcOrigins:layout.Projection]); got != prog.ReadsSrcRegions {
		t.Fatalf("ReadsSrcRegions = %v, but mask reports %v", prog.ReadsSrcRegions, got)
	}
	if !prog.FragmentReadsInternalUniforms && anyNonZeroU32(probe[:layout.Projection]) {
		t.Fatalf("FragmentReadsInternalUniforms = false, but non-projection dwords survived filtering")
	}

	// Generate random 72-dword uniform buffer.
	rng := rand.New(rand.NewPCG(uSeed, uSeed^0xa0761d6478bd642f))
	input := make([]uint32, layout.DwordCount)
	for i := range input {
		input[i] = rng.Uint32()
	}

	// (a) Idempotence: Filter(Filter(x)) == Filter(x).
	once := slices.Clone(input)
	prog.FilterInternalUniforms(once)
	twice := slices.Clone(once)
	prog.FilterInternalUniforms(twice)
	if !bytes.Equal(u32ToBytes(once), u32ToBytes(twice)) {
		t.Fatalf("FilterInternalUniforms is not idempotent:\nonce:  %x\ntwice: %x", once, twice)
	}

	// Every reachable dword must be preserved verbatim; every unreachable dword must be zeroed.
	for i, kept := range probe {
		if kept == 0 {
			if once[i] != 0 {
				t.Fatalf("unreachable dword %d = 0x%08x, want 0", i, once[i])
			}
		} else if once[i] != input[i] {
			t.Fatalf("reachable dword %d mutated from 0x%08x to 0x%08x", i, input[i], once[i])
		}
	}

	// (b) Mutating any unreachable dword must produce byte-for-byte identical filtered output.
	mutated := slices.Clone(input)
	for i, kept := range probe {
		if kept == 0 {
			v := rng.Uint32()
			if v == mutated[i] {
				v ^= 0x5A5AA5A5
			}
			mutated[i] = v
		}
	}
	prog.FilterInternalUniforms(mutated)
	if !bytes.Equal(u32ToBytes(once), u32ToBytes(mutated)) {
		t.Fatalf("mutating unreachable dwords changed FilterInternalUniforms result:\nonce:    %x\nmutated: %x", once, mutated)
	}

	// Trailing user-uniform dwords beyond the 72-dword internal block must be untouched.
	tail := []uint32{rng.Uint32(), rng.Uint32(), rng.Uint32(), rng.Uint32()}
	extended := append(slices.Clone(input), tail...)
	prog.FilterInternalUniforms(extended)
	if !bytes.Equal(u32ToBytes(extended[:layout.DwordCount]), u32ToBytes(once)) {
		t.Fatalf("extended slice internal prefix mismatch")
	}
	if !slices.Equal(extended[layout.DwordCount:], tail) {
		t.Fatalf("FilterInternalUniforms modified trailing dwords beyond internal block")
	}

	// Short and empty slices must not panic and must match the filtered prefix.
	prog.FilterInternalUniforms(nil)
	short := slices.Clone(input[:16])
	prog.FilterInternalUniforms(short)
	if !slices.Equal(short, once[:16]) {
		t.Fatalf("short slice FilterInternalUniforms mismatch")
	}
}

func anyNonZeroU32(s []uint32) bool {
	for _, v := range s {
		if v != 0 {
			return true
		}
	}
	return false
}

func u32ToBytes(s []uint32) []byte {
	out := make([]byte, len(s)*4)
	for i, v := range s {
		binary.LittleEndian.PutUint32(out[i*4:], v)
	}
	return out
}
