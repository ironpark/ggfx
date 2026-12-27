// Copyright 2022 The Ebiten Authors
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

package shader

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/gogpu/naga/ir"
)

// UniformScalar is a Go type that the PutUniform methods accept for one scalar element.
type UniformScalar interface {
	int | int32 | uint32 | float32 | float64
}

// PutUniform writes v, a single scalar, to the uniform name in block.
// An unknown name or a uniform of more than one element panics.
func (p *Program) PutUniform[T UniformScalar](block []uint32, name string, v T) {
	u := p.uniform(name)
	if len(u.Slots) != 1 {
		panicUniformScalar(u)
	}
	block[u.Slots[0]] = uniformBits(u.Name, u.Kinds[0], v)
}

// PutUniformSlice writes v to the uniform name in block, flattened in WGSL order
// (vector components, matrix columns then rows, array elements).
// An unknown name or an element count mismatch panics.
func (p *Program) PutUniformSlice[T UniformScalar](block []uint32, name string, v []T) {
	u := p.uniform(name)
	if len(v) != len(u.Slots) {
		panicUniformLen(u, len(v))
	}
	if len(v) == 0 {
		return
	}
	switch v := any(v).(type) {
	case []float32:
		putFloat32Slice(block, u, v)
	case []float64:
		putFloat64Slice(block, u, v)
	case []int:
		putIntSlice(block, u, v)
	case []int32:
		putInt32Slice(block, u, v)
	case []uint32:
		putUint32Slice(block, u, v)
	}
}

// PutUniformBool writes v, as 0 or 1, to the single-element uniform name in block.
func (p *Program) PutUniformBool(block []uint32, name string, v bool) {
	u := p.uniform(name)
	if len(u.Slots) != 1 {
		panicUniformScalar(u)
	}
	block[u.Slots[0]] = uniformFromBool(u.Kinds[0], v)
}

// uniform returns the uniform name, panicking if the program does not declare it.
// A program has a handful of uniforms, so a scan is as fast as a map.
func (p *Program) uniform(name string) *Uniform {
	for i := range p.Uniforms {
		if p.Uniforms[i].Name == name {
			return &p.Uniforms[i]
		}
	}
	panic(fmt.Sprintf("shader: the shader has no uniform %q", name))
}

// The generic setters are compiled in the caller's package, which does not inline this package's
// unexported functions into them, so they test inline and panic through the panic functions.

const (
	errUniformScalar = "shader: unexpected uniform value for %s: a scalar was given for %d elements"
	errUniformLen    = "shader: unexpected uniform value length for %s: got %d, want %d"
	errUniformFloat  = "shader: unexpected uniform value type for %s: a float was given for an integer uniform"
)

func panicUniformScalar(u *Uniform) {
	panic(fmt.Sprintf(errUniformScalar, u.Name, len(u.Slots)))
}

func panicUniformLen(u *Uniform, n int) {
	panic(fmt.Sprintf(errUniformLen, u.Name, n, len(u.Slots)))
}

func uniformBits[T UniformScalar](name string, kind ir.ScalarKind, v T) uint32 {
	switch v := any(v).(type) {
	case int:
		return uniformFromInteger(kind, int64(v))
	case int32:
		return uniformFromInteger(kind, int64(v))
	case uint32:
		return uniformFromInteger(kind, uint64(v))
	case float32:
		if kind != ir.ScalarFloat {
			panicUniformFloat(name)
		}
		return math.Float32bits(v)
	case float64:
		if kind != ir.ScalarFloat {
			panicUniformFloat(name)
		}
		return math.Float32bits(float32(v))
	}
	panic("shader: not reached")
}

// The uniformFrom functions convert one Go scalar to a uniform element of kind. An integer or a
// bool converts to a float element; a float does not convert to an integer element.

func uniformFromBool(kind ir.ScalarKind, v bool) uint32 {
	var n uint32
	if v {
		n = 1
	}
	return uniformFromInteger(kind, n)
}

func uniformFromInteger[T int64 | uint64 | uint32](kind ir.ScalarKind, v T) uint32 {
	if kind == ir.ScalarFloat {
		return math.Float32bits(float32(v))
	}
	return uint32(v)
}

func panicUniformFloat(name string) {
	panic(fmt.Sprintf(errUniformFloat, name))
}

func putFloat32Slice(block []uint32, u *Uniform, v []float32) {
	if u.hasSingleKind {
		if u.singleKind != ir.ScalarFloat {
			panicUniformFloat(u.Name)
		}
		if u.contiguous {
			slot0 := u.Slots[0]
			dst := block[slot0 : slot0+len(v)]
			copy(dst, unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(v))), len(v)))
			return
		}
		slots := u.Slots
		_ = slots[len(v)-1]
		for j, e := range v {
			block[slots[j]] = math.Float32bits(e)
		}
		return
	}
	slots := u.Slots
	kinds := u.Kinds
	_ = slots[len(v)-1]
	_ = kinds[len(v)-1]
	for j, e := range v {
		if kinds[j] != ir.ScalarFloat {
			panicUniformFloat(u.Name)
		}
		block[slots[j]] = math.Float32bits(e)
	}
}

func putFloat64Slice(block []uint32, u *Uniform, v []float64) {
	if u.hasSingleKind {
		if u.singleKind != ir.ScalarFloat {
			panicUniformFloat(u.Name)
		}
		if u.contiguous {
			slot0 := u.Slots[0]
			dst := block[slot0 : slot0+len(v)]
			for j, e := range v {
				dst[j] = math.Float32bits(float32(e))
			}
			return
		}
		slots := u.Slots
		_ = slots[len(v)-1]
		for j, e := range v {
			block[slots[j]] = math.Float32bits(float32(e))
		}
		return
	}
	slots := u.Slots
	kinds := u.Kinds
	_ = slots[len(v)-1]
	_ = kinds[len(v)-1]
	for j, e := range v {
		if kinds[j] != ir.ScalarFloat {
			panicUniformFloat(u.Name)
		}
		block[slots[j]] = math.Float32bits(float32(e))
	}
}

func putIntSlice(block []uint32, u *Uniform, v []int) {
	if u.hasSingleKind {
		if u.singleKind == ir.ScalarFloat {
			if u.contiguous {
				slot0 := u.Slots[0]
				dst := block[slot0 : slot0+len(v)]
				for j, e := range v {
					dst[j] = math.Float32bits(float32(e))
				}
				return
			}
			slots := u.Slots
			_ = slots[len(v)-1]
			for j, e := range v {
				block[slots[j]] = math.Float32bits(float32(e))
			}
			return
		}
		if u.contiguous {
			slot0 := u.Slots[0]
			dst := block[slot0 : slot0+len(v)]
			for j, e := range v {
				dst[j] = uint32(e)
			}
			return
		}
		slots := u.Slots
		_ = slots[len(v)-1]
		for j, e := range v {
			block[slots[j]] = uint32(e)
		}
		return
	}
	slots := u.Slots
	kinds := u.Kinds
	_ = slots[len(v)-1]
	_ = kinds[len(v)-1]
	for j, e := range v {
		block[slots[j]] = uniformFromInteger(kinds[j], int64(e))
	}
}

func putInt32Slice(block []uint32, u *Uniform, v []int32) {
	if u.hasSingleKind {
		if u.singleKind == ir.ScalarFloat {
			if u.contiguous {
				slot0 := u.Slots[0]
				dst := block[slot0 : slot0+len(v)]
				for j, e := range v {
					dst[j] = math.Float32bits(float32(e))
				}
				return
			}
			slots := u.Slots
			_ = slots[len(v)-1]
			for j, e := range v {
				block[slots[j]] = math.Float32bits(float32(e))
			}
			return
		}
		if u.contiguous {
			slot0 := u.Slots[0]
			dst := block[slot0 : slot0+len(v)]
			copy(dst, unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(v))), len(v)))
			return
		}
		slots := u.Slots
		_ = slots[len(v)-1]
		for j, e := range v {
			block[slots[j]] = uint32(e)
		}
		return
	}
	slots := u.Slots
	kinds := u.Kinds
	_ = slots[len(v)-1]
	_ = kinds[len(v)-1]
	for j, e := range v {
		block[slots[j]] = uniformFromInteger(kinds[j], int64(e))
	}
}

func putUint32Slice(block []uint32, u *Uniform, v []uint32) {
	if u.hasSingleKind {
		if u.singleKind == ir.ScalarFloat {
			if u.contiguous {
				slot0 := u.Slots[0]
				dst := block[slot0 : slot0+len(v)]
				for j, e := range v {
					dst[j] = math.Float32bits(float32(e))
				}
				return
			}
			slots := u.Slots
			_ = slots[len(v)-1]
			for j, e := range v {
				block[slots[j]] = math.Float32bits(float32(e))
			}
			return
		}
		if u.contiguous {
			slot0 := u.Slots[0]
			copy(block[slot0:slot0+len(v)], v)
			return
		}
		slots := u.Slots
		_ = slots[len(v)-1]
		for j, e := range v {
			block[slots[j]] = e
		}
		return
	}
	slots := u.Slots
	kinds := u.Kinds
	_ = slots[len(v)-1]
	_ = kinds[len(v)-1]
	for j, e := range v {
		block[slots[j]] = uniformFromInteger(kinds[j], uint64(e))
	}
}
