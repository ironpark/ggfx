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

// The HLSL compiler (D3DCompile) can remove a rounding step in a shader with nested loops. Its optimizer
// takes some values that the loops change for whole numbers, such as the sum of 0 and many times 0.25. It then
// removes floor, fract, trunc, ceil, round, and the conversion to a signed integer, inside the loops and after
// them, and gives no error. So a shader with a loop rounds with integer operations on the bits of the value.
// The result does not depend on what the compiler knows about the value.

// roundFuncs gives the function of roundText that each rounding opcode calls in a shader with a loop.
var roundFuncs = map[string]string{
	"FLR": "floor_bits", "FRC": "fract_bits", "TRUNC": "trunc_bits", "CEIL": "ceil_bits", "ROUND": "round_bits",
}

// roundText holds the functions of roundFuncs. trunc_bits sets the fraction bits of each component to 0. An
// exponent field below 127 is an absolute value below 1, and 150 or more is a whole number, an infinity, or a
// NaN. round_bits rounds a half to the even number, as round of WGSL does.
const roundText = `fn trunc_bits(v: vec4<f32>) -> vec4<f32> {
  let b = bitcast<vec4<u32>>(v);
  let e = (b >> vec4<u32>(23u)) & vec4<u32>(255u);
  let m = select(vec4<u32>(8388607u) >> ((e - vec4<u32>(127u)) & vec4<u32>(31u)), vec4<u32>(2147483647u), e < vec4<u32>(127u));
  return bitcast<vec4<f32>>(select(b & ~m, b, e >= vec4<u32>(150u)));
}
fn floor_bits(v: vec4<f32>) -> vec4<f32> {
  let t = trunc_bits(v);
  return select(t, t - vec4<f32>(1.0), v < t);
}
fn ceil_bits(v: vec4<f32>) -> vec4<f32> {
  let t = trunc_bits(v);
  return select(t, t + vec4<f32>(1.0), v > t);
}
fn fract_bits(v: vec4<f32>) -> vec4<f32> {
  return v - floor_bits(v);
}
fn round_bits(v: vec4<f32>) -> vec4<f32> {
  let t = trunc_bits(v);
  let d = abs(v - t);
  let odd = trunc_bits(t * 0.5) != t * 0.5;
  let one = bitcast<vec4<f32>>((bitcast<vec4<u32>>(v) & vec4<u32>(2147483648u)) | vec4<u32>(1065353216u));
  return select(t, t + one, (d > vec4<f32>(0.5)) | ((d == vec4<f32>(0.5)) & odd));
}
`

// roundHelpers returns roundText when s holds a loop and an opcode that needs it.
func roundHelpers(s *Shader) string {
	if !hasLoop(s) {
		return ""
	}
	for _, in := range s.Code {
		if roundFuncs[in.Op] != "" || in.Op == "F2I" {
			return roundText
		}
	}
	return ""
}

// floatText is floatExpr with the functions of roundText in a shader with a loop.
func (w writer) floatText(op string, args []string) (string, error) {
	if name := roundFuncs[op]; w.loop && name != "" {
		return name + args[0], nil
	}
	return floatExpr(op, args)
}

// uintText is uintExpr with trunc_bits for F2I in a shader with a loop. The HLSL compiler replaces a
// conversion to a signed integer and back by its operand when it takes the operand for a whole number.
func (w writer) uintText(op string, args []string) (string, error) {
	if w.loop && op == "F2I" {
		return uintExpr(op, []string{"trunc_bits" + args[0]})
	}
	return uintExpr(op, args)
}
