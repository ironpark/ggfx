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
	"testing"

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

func BenchmarkPutUniform(b *testing.B) {
	s := newTestProgram(b)
	block := make([]uint32, s.UniformDwordCount)
	b.ReportAllocs()
	for n := range b.N {
		putTestUniforms(s, block, float32(n%2))
	}
}
