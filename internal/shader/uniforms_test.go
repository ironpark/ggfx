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
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/internal/shader"
)

const uniformsTestShader = `
struct Uniforms {
	scale: f32,
	offset: vec2f,
	m: mat3x3f,
	colors: array<vec4f, 2>,
	index: i32,
	count: u32,
	on: u32,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	let c = u.m * vec3f(1.0, 1.0, 0.0);
	return u.colors[u.index] * u.scale + vec4f(u.offset, c.x, c.y) * f32(u.count + u.on);
}
`

func newTestProgram(tb testing.TB) *shader.Program {
	tb.Helper()
	program, err := shader.CompileUser([]byte(uniformsTestShader))
	if err != nil {
		tb.Fatal(err)
	}
	return program
}

var (
	testOffset = []float32{0.25, 0.125}
	testM      = []float32{0, 0, 0.5, 0, 0.125, 0, 0, 0, 0}
	testColors = []float32{1, 1, 1, 1, 0.5, 0.25, 0, 1}
)

func putTestUniforms(s *shader.Program, block []uint32, scale float32) {
	s.PutUniform(block, "scale", scale)
	s.PutUniformSlice(block, "offset", testOffset)
	s.PutUniformSlice(block, "m", testM)
	s.PutUniformSlice(block, "colors", testColors)
	s.PutUniform(block, "index", 1)
	s.PutUniform(block, "count", uint32(4))
	s.PutUniformBool(block, "on", true)
}

// TestPutUniformLayout checks that the typed setters lay values out according to WGSL uniform
// address space alignment rules, including mat3x3 column padding and integer-to-float conversion.
func TestPutUniformLayout(t *testing.T) {
	s := newTestProgram(t)
	got := make([]uint32, s.UniformDwordCount)
	putTestUniforms(s, got, 0.5)

	f := math.Float32bits
	// WGSL std140/uniform layout for uniformsTestShader:
	//  0: scale (f32)
	//  1: pad
	//  2..3: offset (vec2f, align 8)
	//  4..15: m (mat3x3f, 3 columns of vec3f padded to 4 dwords each)
	//  16..23: colors (array<vec4f, 2>, align 16)
	//  24: index (i32)
	//  25: count (u32)
	//  26: on (u32)
	//  27: struct tail pad to 16-byte multiple
	want := []uint32{
		f(0.5), 0,
		f(0.25), f(0.125),
		f(0), f(0), f(0.5), 0,
		f(0), f(0.125), f(0), 0,
		f(0), f(0), f(0), 0,
		f(1), f(1), f(1), f(1),
		f(0.5), f(0.25), f(0), f(1),
		1, 4, 1, 0,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:  %v\nwant: %v", got, want)
	}

	// Integers and bools convert to float uniforms.
	got = make([]uint32, s.UniformDwordCount)
	s.PutUniform(got, "scale", -3)
	s.PutUniformSlice(got, "offset", []int{2, -1})
	if got[0] != f(-3) || got[2] != f(2) || got[3] != f(-1) {
		t.Errorf("integer-to-float conversion: got slots (%x, %x, %x), want (%x, %x, %x)",
			got[0], got[2], got[3], f(-3), f(2), f(-1))
	}
	s.PutUniformBool(got, "scale", true)
	if got[0] != f(1) {
		t.Errorf("bool-to-float conversion: got %x, want %x", got[0], f(1))
	}
}

func TestPutUniformSliceAllTypesAndPaths(t *testing.T) {
	prog, err := shader.CompileUser([]byte(`
struct ContigMixed {
	f: f32,
	s: i32,
	u: u32,
	g: f32,
}
struct NonContigMixed {
	f: f32,
	s: i32,
	v: vec3f,
	u: u32,
}
struct Uniforms {
	contig_f: vec4f,
	mat3: mat3x3f,
	contig_i: vec4<i32>,
	contig_u: vec4<u32>,
	cmixed: ContigMixed,
	nmixed: NonContigMixed,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	let m = u.mat3 * vec3f(1.0);
	return u.contig_f + vec4f(m, 0.0) + vec4f(u.contig_i) + vec4f(u.contig_u) +
		vec4f(u.cmixed.f, f32(u.cmixed.s), f32(u.cmixed.u), u.cmixed.g) +
		vec4f(u.nmixed.f, u.nmixed.v.xy, f32(u.nmixed.s) + f32(u.nmixed.u) + u.nmixed.v.z);
}
`))
	if err != nil {
		t.Fatal(err)
	}

	f := math.Float32bits
	i32bits := func(x int32) uint32 { return uint32(x) }
	negZero := float32(math.Copysign(0, -1))

	slotsOf := func(name string) []int {
		for _, u := range prog.Uniforms {
			if u.Name == name {
				return u.Slots
			}
		}
		t.Fatalf("uniform %q not found", name)
		return nil
	}
	readSlots := func(block []uint32, name string) []uint32 {
		slots := slotsOf(name)
		out := make([]uint32, len(slots))
		for i, s := range slots {
			out[i] = block[s]
		}
		return out
	}

	// 1. Contiguous float32 (including -0.0), float64, int, int32, uint32 (high-bit unsigned).
	t.Run("contiguous_float", func(t *testing.T) {
		block := make([]uint32, prog.UniformDwordCount)
		prog.PutUniformSlice(block, "contig_f", []float32{negZero, 1.5, -2.25, 3.75})
		if got, want := readSlots(block, "contig_f"), []uint32{f(negZero), f(1.5), f(-2.25), f(3.75)}; !slices.Equal(got, want) {
			t.Errorf("float32: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "contig_f", []float64{0.5, -1.25, 2.5, 4.0})
		if got, want := readSlots(block, "contig_f"), []uint32{f(0.5), f(-1.25), f(2.5), f(4.0)}; !slices.Equal(got, want) {
			t.Errorf("float64: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "contig_f", []int{-5, 0, 7, 100})
		if got, want := readSlots(block, "contig_f"), []uint32{f(-5), f(0), f(7), f(100)}; !slices.Equal(got, want) {
			t.Errorf("int: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "contig_f", []int32{-12, 34, -56, 78})
		if got, want := readSlots(block, "contig_f"), []uint32{f(-12), f(34), f(-56), f(78)}; !slices.Equal(got, want) {
			t.Errorf("int32: got %x, want %x", got, want)
		}
		// High-bit uint32 must convert as unsigned float32, NOT signed negative.
		prog.PutUniformSlice(block, "contig_f", []uint32{0, 1, 0x80000000, 0x80000100})
		if got, want := readSlots(block, "contig_f"), []uint32{f(0), f(1), f(float32(uint32(0x80000000))), f(float32(uint32(0x80000100)))}; !slices.Equal(got, want) {
			t.Errorf("uint32: got %x, want %x", got, want)
		}
	})

	// 2. Non-contiguous float (mat3x3f: padded columns).
	t.Run("non_contiguous_float", func(t *testing.T) {
		block := make([]uint32, prog.UniformDwordCount)
		prog.PutUniformSlice(block, "mat3", []float32{1, 2, 3, 4, 5, 6, 7, 8, 9})
		if got, want := readSlots(block, "mat3"), []uint32{f(1), f(2), f(3), f(4), f(5), f(6), f(7), f(8), f(9)}; !slices.Equal(got, want) {
			t.Errorf("float32 mat3: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "mat3", []float64{9, 8, 7, 6, 5, 4, 3, 2, 1})
		if got, want := readSlots(block, "mat3"), []uint32{f(9), f(8), f(7), f(6), f(5), f(4), f(3), f(2), f(1)}; !slices.Equal(got, want) {
			t.Errorf("float64 mat3: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "mat3", []int{-1, -2, -3, 0, 1, 2, 3, 4, 5})
		if got, want := readSlots(block, "mat3"), []uint32{f(-1), f(-2), f(-3), f(0), f(1), f(2), f(3), f(4), f(5)}; !slices.Equal(got, want) {
			t.Errorf("int mat3: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "mat3", []int32{1, -1, 2, -2, 3, -3, 4, -4, 5})
		if got, want := readSlots(block, "mat3"), []uint32{f(1), f(-1), f(2), f(-2), f(3), f(-3), f(4), f(-4), f(5)}; !slices.Equal(got, want) {
			t.Errorf("int32 mat3: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "mat3", []uint32{0x80000000, 1, 2, 3, 4, 5, 6, 7, 8})
		if got, want := readSlots(block, "mat3"), []uint32{f(float32(uint32(0x80000000))), f(1), f(2), f(3), f(4), f(5), f(6), f(7), f(8)}; !slices.Equal(got, want) {
			t.Errorf("uint32 mat3: got %x, want %x", got, want)
		}
	})

	// 3. Contiguous signed/unsigned integer vectors (specifically testing ScalarSint == 0).
	t.Run("contiguous_integers", func(t *testing.T) {
		block := make([]uint32, prog.UniformDwordCount)
		prog.PutUniformSlice(block, "contig_i", []int{-1, 0, 42, -99})
		if got, want := readSlots(block, "contig_i"), []uint32{^uint32(0), 0, 42, i32bits(-99)}; !slices.Equal(got, want) {
			t.Errorf("int -> vec4<i32>: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "contig_i", []int32{-7, 8, -9, 10})
		if got, want := readSlots(block, "contig_i"), []uint32{i32bits(-7), 8, i32bits(-9), 10}; !slices.Equal(got, want) {
			t.Errorf("int32 -> vec4<i32>: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "contig_u", []uint32{1, 2, 0x80000000, 0xffffffff})
		if got, want := readSlots(block, "contig_u"), []uint32{1, 2, 0x80000000, 0xffffffff}; !slices.Equal(got, want) {
			t.Errorf("uint32 -> vec4<u32>: got %x, want %x", got, want)
		}
	})

	// 4. Mixed-kind structs (both contiguous and non-contiguous).
	t.Run("mixed_kind_structs", func(t *testing.T) {
		block := make([]uint32, prog.UniformDwordCount)
		// ContigMixed: [Float, Sint, Uint, Float]
		prog.PutUniformSlice(block, "cmixed", []int{-3, -4, 5, 6})
		if got, want := readSlots(block, "cmixed"), []uint32{f(-3), i32bits(-4), 5, f(6)}; !slices.Equal(got, want) {
			t.Errorf("int -> ContigMixed: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "cmixed", []int32{1, -2, 3, -4})
		if got, want := readSlots(block, "cmixed"), []uint32{f(1), i32bits(-2), 3, f(-4)}; !slices.Equal(got, want) {
			t.Errorf("int32 -> ContigMixed: got %x, want %x", got, want)
		}
		prog.PutUniformSlice(block, "cmixed", []uint32{0x80000000, 7, 8, 9})
		if got, want := readSlots(block, "cmixed"), []uint32{f(float32(uint32(0x80000000))), 7, 8, f(9)}; !slices.Equal(got, want) {
			t.Errorf("uint32 -> ContigMixed: got %x, want %x", got, want)
		}

		// NonContigMixed: [Float, Sint, Float, Float, Float, Uint]
		prog.PutUniformSlice(block, "nmixed", []int{1, -2, 3, -4, 5, 6})
		if got, want := readSlots(block, "nmixed"), []uint32{f(1), i32bits(-2), f(3), f(-4), f(5), 6}; !slices.Equal(got, want) {
			t.Errorf("int -> NonContigMixed: got %x, want %x", got, want)
		}
	})

	// 5. Validation panics must match exact error semantics across all paths.
	t.Run("panics", func(t *testing.T) {
		block := make([]uint32, prog.UniformDwordCount)
		cases := []struct {
			name string
			want string
			fn   func()
		}{
			{"float32_on_sint", "a float was given for an integer uniform", func() {
				prog.PutUniformSlice(block, "contig_i", []float32{1, 2, 3, 4})
			}},
			{"float64_on_sint", "a float was given for an integer uniform", func() {
				prog.PutUniformSlice(block, "contig_i", []float64{1, 2, 3, 4})
			}},
			{"float32_on_uint", "a float was given for an integer uniform", func() {
				prog.PutUniformSlice(block, "contig_u", []float32{1, 2, 3, 4})
			}},
			{"float32_on_contig_mixed", "a float was given for an integer uniform", func() {
				prog.PutUniformSlice(block, "cmixed", []float32{1, 2, 3, 4})
			}},
			{"float64_on_noncontig_mixed", "a float was given for an integer uniform", func() {
				prog.PutUniformSlice(block, "nmixed", []float64{1, 2, 3, 4, 5, 6})
			}},
			{"length_mismatch", "unexpected uniform value length", func() {
				prog.PutUniformSlice(block, "contig_f", []float32{1, 2, 3})
			}},
			{"unknown_name", "has no uniform", func() {
				prog.PutUniformSlice(block, "missing", []float32{1})
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				defer func() {
					r := recover()
					if r == nil {
						t.Fatal("expected panic")
					}
					if msg := r.(string); !strings.Contains(msg, tc.want) {
						t.Errorf("panic = %q, want substring %q", msg, tc.want)
					}
				}()
				tc.fn()
			})
		}
	})

	// 6. Zero-length and hand-constructed Uniform fallback safety.
	t.Run("zero_length_and_unfinalized_uniform", func(t *testing.T) {
		p := &shader.Program{
			Uniforms: []shader.Uniform{
				{Name: "empty"},
				{
					Name:  "manual",
					Slots: []int{0, 2},
					Kinds: []ir.ScalarKind{ir.ScalarFloat, ir.ScalarSint},
				},
			},
		}
		p.PutUniformSlice(nil, "empty", []float32{})
		block := make([]uint32, 4)
		p.PutUniformSlice(block, "manual", []int{3, -7})
		if block[0] != f(3) || block[2] != i32bits(-7) {
			t.Errorf("manual fallback: got block=%x", block)
		}
	})
}

func BenchmarkPutUniform(b *testing.B) {
	s := newTestProgram(b)
	block := make([]uint32, s.UniformDwordCount)
	b.ReportAllocs()
	for n := range b.N {
		putTestUniforms(s, block, float32(n%2))
	}
}

func BenchmarkPutUniformSliceContiguousFloat32(b *testing.B) {
	prog, err := shader.CompileUser([]byte(`
struct Uniforms {
	palette: array<vec4f, 64>,
}
@group(1) @binding(0) var<uniform> u: Uniforms;
fn fragment(v: Vertex) -> vec4f { return u.palette[0]; }
`))
	if err != nil {
		b.Fatal(err)
	}
	block := make([]uint32, prog.UniformDwordCount)
	data := make([]float32, 64*4)
	for i := range data {
		data[i] = float32(i) * 0.25
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		prog.PutUniformSlice(block, "palette", data)
	}
}
