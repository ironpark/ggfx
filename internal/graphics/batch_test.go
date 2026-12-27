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

package graphics

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

// batchCounts covers the counts around the SIMD threshold and the SIMD block sizes.
var batchCounts = []int{0, 1, 2, 3, 7, 8, 9, 15, 16, 17, 23, 24, 31, 32, 33, 100, 1000, 1027}

// randomFloat32 returns a float32 that is sometimes a special value, so that the SIMD and the Go
// implementations are compared on signed zeros, infinities, and NaNs too.
func randomFloat32(r *rand.Rand) float32 {
	switch r.IntN(16) {
	case 0:
		return 0
	case 1:
		return negZero
	case 2:
		return float32(math.Inf(1))
	case 3:
		return float32(math.NaN())
	case 4:
		return math.Float32frombits(r.Uint32())
	}
	return (r.Float32() - 0.5) * 2048
}

func randomFloat32s(r *rand.Rand, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = randomFloat32(r)
	}
	return s
}

func sameFloat32Bits(a, b []float32) bool {
	return slices.EqualFunc(a, b, func(x, y float32) bool {
		if math.IsNaN(float64(x)) && math.IsNaN(float64(y)) {
			// NaN payloads can differ between the implementations.
			return true
		}
		return math.Float32bits(x) == math.Float32bits(y)
	})
}

func TestConvertVertices(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	offsets := [][4]float32{
		{0, 0, 0, 0},
		{negZero, negZero, negZero, negZero},
		{-3, 5, 0.5, -1024},
	}
	for _, n := range batchCounts {
		for _, flags := range []ConvertVerticesFlags{0, ConvertVerticesPremultiplyAlpha, ConvertVerticesCopyCustom, ConvertVerticesPremultiplyAlpha | ConvertVerticesCopyCustom} {
			for _, o := range offsets {
				t.Run(fmt.Sprintf("n=%d/flags=%d/offset=%v", n, flags, o), func(t *testing.T) {
					src := randomFloat32s(r, n*VertexFloatCount)
					init := randomFloat32s(r, n*VertexFloatCount+1)

					got := slices.Clone(init)
					ConvertVertices(got, src, o[0], o[1], o[2], o[3], flags)
					want := slices.Clone(init)
					convertVerticesGeneric(want, src, o[0], o[1], o[2], o[3], flags)
					if !sameFloat32Bits(got, want) {
						t.Errorf("got: %v, want: %v", got, want)
					}
				})
			}
		}
	}
}

func TestTranslateVertices(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for _, n := range batchCounts {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			vs := randomFloat32s(r, n*VertexFloatCount)
			o := randomFloat32s(r, 4)

			got := slices.Clone(vs)
			TranslateVertices(got, o[0], o[1], o[2], o[3])
			want := slices.Clone(vs)
			translateVerticesGeneric(want, o[0], o[1], o[2], o[3])
			if !sameFloat32Bits(got, want) {
				t.Errorf("got: %v, want: %v", got, want)
			}
		})
	}
}

var specialFloat32s = []float32{
	0,
	negZero,
	1,
	-1,
	0.5,
	-0.25,
	math.Float32frombits(0x00000001), // smallest positive subnormal
	math.Float32frombits(0x007fffff), // largest positive subnormal
	math.Float32frombits(0x80000001), // smallest negative subnormal
	math.Float32frombits(0x807fffff), // largest negative subnormal
	math.SmallestNonzeroFloat32,
	math.MaxFloat32,
	-math.MaxFloat32,
	float32(math.Inf(1)),
	float32(math.Inf(-1)),
	float32(math.NaN()),
	math.Float32frombits(0x7f800001), // signaling NaN
}

func fillSpecialFloat32s(r *rand.Rand, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		if i < len(specialFloat32s) {
			s[i] = specialFloat32s[i]
		} else if r.IntN(4) == 0 {
			s[i] = specialFloat32s[r.IntN(len(specialFloat32s))]
		} else {
			s[i] = randomFloat32(r)
		}
	}
	return s
}

func TestConvertVerticesDifferentialAllLengths(t *testing.T) {
	r := rand.New(rand.NewPCG(11, 22))
	offsets := [][4]float32{
		{0, 0, 0, 0},
		{negZero, negZero, negZero, negZero},
		{0, negZero, -3.5, float32(math.Inf(1))},
		{float32(math.NaN()), float32(math.Inf(-1)), math.SmallestNonzeroFloat32, -0.5},
		{-17.25, 42.5, 100, -200},
	}
	allFlags := []ConvertVerticesFlags{
		0,
		ConvertVerticesPremultiplyAlpha,
		ConvertVerticesCopyCustom,
		ConvertVerticesPremultiplyAlpha | ConvertVerticesCopyCustom,
	}

	for n := 0; n <= 257; n++ {
		src := fillSpecialFloat32s(r, n*VertexFloatCount)
		init := fillSpecialFloat32s(r, n*VertexFloatCount+4)
		for _, flags := range allFlags {
			o := offsets[(n+int(flags))%len(offsets)]

			// Out-of-place via public API.
			got := slices.Clone(init)
			ConvertVertices(got, src, o[0], o[1], o[2], o[3], flags)
			want := slices.Clone(init)
			convertVerticesGeneric(want, src, o[0], o[1], o[2], o[3], flags)
			if !sameFloat32Bits(got, want) {
				t.Fatalf("ConvertVertices out-of-place mismatch at n=%d flags=%d offset=%v", n, flags, o)
			}

			// Direct SIMD kernel test for all n >= 1 (including below simdMinCount) and in-place dst == src.
			if useSIMD && n > 0 {
				gotSIMD := slices.Clone(init)
				off := o
				convertVerticesSIMD(&gotSIMD[0], &src[0], n, &off, flags)
				if !sameFloat32Bits(gotSIMD, want) {
					t.Fatalf("convertVerticesSIMD mismatch at n=%d flags=%d offset=%v", n, flags, o)
				}

				inPlaceGot := slices.Clone(src)
				inPlaceWant := slices.Clone(src)
				convertVerticesSIMD(&inPlaceGot[0], &inPlaceGot[0], n, &off, flags)
				convertVerticesGeneric(inPlaceWant, inPlaceWant, o[0], o[1], o[2], o[3], flags)
				if !sameFloat32Bits(inPlaceGot, inPlaceWant) {
					t.Fatalf("convertVerticesSIMD in-place mismatch at n=%d flags=%d offset=%v", n, flags, o)
				}
			}
		}
	}
}

func TestTranslateVerticesDifferentialAllLengths(t *testing.T) {
	r := rand.New(rand.NewPCG(33, 44))
	offsets := [][4]float32{
		{0, 0, 0, 0},
		{negZero, negZero, negZero, negZero},
		{0, negZero, 0, negZero},
		{negZero, 0, negZero, 0},
		{-13.5, 27.25, 128, -64},
		{float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN()), math.SmallestNonzeroFloat32},
	}

	for n := 0; n <= 257; n++ {
		base := fillSpecialFloat32s(r, n*VertexFloatCount+4)
		for _, o := range offsets {
			got := slices.Clone(base)
			TranslateVertices(got[:n*VertexFloatCount], o[0], o[1], o[2], o[3])
			want := slices.Clone(base)
			translateVerticesGeneric(want[:n*VertexFloatCount], o[0], o[1], o[2], o[3])
			if !sameFloat32Bits(got, want) {
				t.Fatalf("TranslateVertices mismatch at n=%d offset=%v", n, o)
			}

			if useSIMD && n > 0 {
				gotSIMD := slices.Clone(base)
				off := o
				translateVerticesSIMD(&gotSIMD[0], n, &off)
				if !sameFloat32Bits(gotSIMD, want) {
					t.Fatalf("translateVerticesSIMD mismatch at n=%d offset=%v", n, o)
				}
			}
		}
	}

	// Explicitly verify -0.0 fast-path preserves -0.0 while +0.0 converts -0.0 to +0.0.
	vsNeg := make([]float32, 32*VertexFloatCount)
	for i := range vsNeg {
		vsNeg[i] = negZero
	}
	TranslateVertices(vsNeg, negZero, negZero, negZero, negZero)
	for i := 0; i < len(vsNeg); i += VertexFloatCount {
		for k := range 4 {
			if math.Float32bits(vsNeg[i+k]) != negZeroBits {
				t.Fatalf("TranslateVertices(-0) altered -0 at vertex %d lane %d: got %#x", i/VertexFloatCount, k, math.Float32bits(vsNeg[i+k]))
			}
		}
	}
	TranslateVertices(vsNeg, 0, 0, 0, 0)
	for i := 0; i < len(vsNeg); i += VertexFloatCount {
		for k := range 4 {
			if math.Float32bits(vsNeg[i+k]) != 0 {
				t.Fatalf("TranslateVertices(+0) did not normalize -0 at vertex %d lane %d: got %#x", i/VertexFloatCount, k, math.Float32bits(vsNeg[i+k]))
			}
		}
	}
}

func quadInstancesToFloats(qs []QuadInstance) []float32 {
	out := make([]float32, 0, len(qs)*QuadInstanceFloatCount)
	for _, q := range qs {
		out = append(out,
			q.DstX0, q.DstY0, q.DstX1, q.DstY1,
			q.SrcX0, q.SrcY0, q.SrcX1, q.SrcY1,
			q.ColorR, q.ColorG, q.ColorB, q.ColorA,
		)
	}
	return out
}

func randomQuadInstances(r *rand.Rand, n int) []QuadInstance {
	fs := fillSpecialFloat32s(r, n*QuadInstanceFloatCount)
	qs := make([]QuadInstance, n)
	for i := range qs {
		b := fs[i*QuadInstanceFloatCount : (i+1)*QuadInstanceFloatCount]
		qs[i] = QuadInstance{
			DstX0: b[0], DstY0: b[1], DstX1: b[2], DstY1: b[3],
			SrcX0: b[4], SrcY0: b[5], SrcX1: b[6], SrcY1: b[7],
			ColorR: b[8], ColorG: b[9], ColorB: b[10], ColorA: b[11],
		}
	}
	return qs
}

func TestTranslateQuadInstancesDifferentialAllLengths(t *testing.T) {
	r := rand.New(rand.NewPCG(55, 66))
	offsets := [][4]float32{
		{0, 0, 0, 0},
		{negZero, negZero, negZero, negZero},
		{1, 0, 0, 0},
		{0, 0, 5, -7},
		{-13.5, 27.25, 128, -64},
		{float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN()), math.SmallestNonzeroFloat32},
	}

	for n := 0; n <= 257; n++ {
		// Allocate 1 extra sentinel quad past n to detect out-of-bounds writes.
		base := randomQuadInstances(r, n+1)
		for _, o := range offsets {
			got := slices.Clone(base)
			TranslateQuadInstances(got[:n], o[0], o[1], o[2], o[3])
			want := slices.Clone(base)
			if !(o[0] == 0 && o[1] == 0 && o[2] == 0 && o[3] == 0) {
				translateQuadInstancesGeneric(want[:n], o[0], o[1], o[2], o[3])
			}
			if !sameFloat32Bits(quadInstancesToFloats(got), quadInstancesToFloats(want)) {
				t.Fatalf("TranslateQuadInstances mismatch at n=%d offset=%v", n, o)
			}

			// Verify ColorR..ColorA are never modified bit-for-bit.
			for i := range n {
				if math.Float32bits(got[i].ColorR) != math.Float32bits(base[i].ColorR) ||
					math.Float32bits(got[i].ColorG) != math.Float32bits(base[i].ColorG) ||
					math.Float32bits(got[i].ColorB) != math.Float32bits(base[i].ColorB) ||
					math.Float32bits(got[i].ColorA) != math.Float32bits(base[i].ColorA) {
					t.Fatalf("TranslateQuadInstances altered color at n=%d quad=%d", n, i)
				}
			}

			// Direct SIMD kernel differential check against raw generic loop for all n >= 1.
			if useSIMD && n > 0 {
				gotSIMD := slices.Clone(base)
				off := [8]float32{o[0], o[1], o[0], o[1], o[2], o[3], o[2], o[3]}
				translateQuadInstancesSIMD(&gotSIMD[0], n, &off)
				wantRaw := slices.Clone(base)
				translateQuadInstancesGeneric(wantRaw[:n], o[0], o[1], o[2], o[3])
				if !sameFloat32Bits(quadInstancesToFloats(gotSIMD), quadInstancesToFloats(wantRaw)) {
					t.Fatalf("translateQuadInstancesSIMD mismatch at n=%d offset=%v", n, o)
				}
			}
		}
	}
}

func BenchmarkTranslateQuadInstances(b *testing.B) {
	for _, n := range []int{4, 16, 64, 4096} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				qs := make([]QuadInstance, n)
				b.SetBytes(int64(QuadInstanceBytes * len(qs)))
				for b.Loop() {
					if simd {
						TranslateQuadInstances(qs, 1, 2, 3, 4)
					} else {
						translateQuadInstancesGeneric(qs, 1, 2, 3, 4)
					}
				}
			})
		}
	}
}

func TestWidenIndices(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for _, n := range batchCounts {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			src := make([]uint16, n)
			for i := range src {
				src[i] = uint16(r.Uint32())
			}
			// A sentinel after the last element must be kept.
			got := make([]uint32, n+1)
			got[n] = 0xdeadbeef
			WidenIndices(got, src)
			want := make([]uint32, n+1)
			want[n] = 0xdeadbeef
			widenIndicesGeneric(want, src)
			if !slices.Equal(got, want) {
				t.Errorf("got: %v, want: %v", got, want)
			}
		})
	}
}

func TestOffsetIndices(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	for _, n := range batchCounts {
		for _, offset := range []uint32{0, 1, 1 << 16, math.MaxUint32} {
			t.Run(fmt.Sprintf("n=%d/offset=%d", n, offset), func(t *testing.T) {
				is := make([]uint32, n+1)
				for i := range is {
					is[i] = r.Uint32()
				}
				got := slices.Clone(is)
				OffsetIndices(got[:n], offset)
				want := slices.Clone(is)
				offsetIndicesGeneric(want[:n], offset)
				if !slices.Equal(got, want) {
					t.Errorf("got: %v, want: %v", got, want)
				}
			})
		}
	}
}

func TestMaxIndex(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 10))
	for _, n := range batchCounts {
		// Put the maximum at each position, including the tail that SIMD does not cover.
		for pos := range max(n, 1) {
			is := make([]uint32, n)
			for i := range is {
				is[i] = r.Uint32N(1 << 20)
			}
			if n > 0 {
				is[pos] = math.MaxUint32 - uint32(r.IntN(2))
			}
			if got, want := MaxIndex(is), maxIndexGeneric(is); got != want {
				t.Errorf("n=%d, pos=%d: got: %d, want: %d", n, pos, got, want)
			}
		}
	}
}

func BenchmarkConvertVertices(b *testing.B) {
	for _, n := range []int{4, 16, 64, 4096} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				src := make([]float32, n*VertexFloatCount)
				dst := make([]float32, n*VertexFloatCount)
				b.SetBytes(int64(4 * len(src)))
				for b.Loop() {
					if simd {
						ConvertVertices(dst, src, 1, 2, 3, 4, ConvertVerticesPremultiplyAlpha)
					} else {
						convertVerticesGeneric(dst, src, 1, 2, 3, 4, ConvertVerticesPremultiplyAlpha)
					}
				}
			})
		}
	}
}

func BenchmarkTranslateVertices(b *testing.B) {
	for _, n := range []int{4, 16, 64, 4096} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				vs := make([]float32, n*VertexFloatCount)
				b.SetBytes(int64(4 * len(vs)))
				for b.Loop() {
					if simd {
						TranslateVertices(vs, 1, 2, 3, 4)
					} else {
						translateVerticesGeneric(vs, 1, 2, 3, 4)
					}
				}
			})
		}
	}
}

func BenchmarkWidenIndices(b *testing.B) {
	for _, n := range []int{6, 24, 96, 6144} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				src := make([]uint16, n)
				dst := make([]uint32, n)
				b.SetBytes(int64(2 * n))
				for b.Loop() {
					if simd {
						WidenIndices(dst, src)
					} else {
						widenIndicesGeneric(dst, src)
					}
				}
			})
		}
	}
}

func BenchmarkOffsetIndices(b *testing.B) {
	for _, n := range []int{6, 24, 96, 6144} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				is := make([]uint32, n)
				b.SetBytes(int64(4 * n))
				for b.Loop() {
					if simd {
						OffsetIndices(is, 1)
					} else {
						offsetIndicesGeneric(is, 1)
					}
				}
			})
		}
	}
}

func BenchmarkMaxIndex(b *testing.B) {
	for _, n := range []int{6, 24, 96, 6144} {
		for _, simd := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/simd=%t", n, simd), func(b *testing.B) {
				is := make([]uint32, n)
				b.SetBytes(int64(4 * n))
				for b.Loop() {
					if simd {
						MaxIndex(is)
					} else {
						maxIndexGeneric(is)
					}
				}
			})
		}
	}
}
