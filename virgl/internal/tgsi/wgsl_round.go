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
const roundText = truncBitsText + floorBitsText + roundBitsText

// truncBitsText holds trunc_bits, which each other function of roundText calls.
const truncBitsText = `fn trunc_bits(v: vec4<f32>) -> vec4<f32> {
  let b = bitcast<vec4<u32>>(v);
  let e = (b >> vec4<u32>(23u)) & vec4<u32>(255u);
  let m = select(vec4<u32>(8388607u) >> ((e - vec4<u32>(127u)) & vec4<u32>(31u)), vec4<u32>(2147483647u), e < vec4<u32>(127u));
  return bitcast<vec4<f32>>(select(b & ~m, b, e >= vec4<u32>(150u)));
}
`

// floorBitsText holds floor_bits, ceil_bits, and fract_bits.
const floorBitsText = `fn floor_bits(v: vec4<f32>) -> vec4<f32> {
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
`

// roundBitsText holds round_bits. It calls trunc_bits. The comparison "!=" of odd has two whole numbers or
// two values that are not finite. For a value that is not finite, d is a NaN, both comparisons of d are
// false, and odd is not read. So an ordered "!=" gives the result of the unordered "!=" of WGSL here, and
// the text needs no form for WGSLOptions.UnorderedFloatNeq.
const roundBitsText = `fn round_bits(v: vec4<f32>) -> vec4<f32> {
  let t = trunc_bits(v);
  let d = abs(v - t);
  let odd = trunc_bits(t * 0.5) != t * 0.5;
  let one = bitcast<vec4<f32>>((bitcast<vec4<u32>>(v) & vec4<u32>(2147483648u)) | vec4<u32>(1065353216u));
  return select(t, t + one, (d > vec4<f32>(0.5)) | ((d == vec4<f32>(0.5)) & odd));
}
`

// clampF2IText holds f2i_clamp and f2u_clamp. The SPIR-V writer of naga emits bare OpConvertFToS and
// OpConvertFToU, which leave NaN and out-of-range floats undefined in SPIR-V. Clamping in WGSL with
// ordered comparisons matches the naga HLSL/MSL helpers on every float32 value including NaN and ±Inf.
const f2iClampText = `fn f2i_clamp(v: vec4<f32>) -> vec4<i32> {
  let hi = select(vec4<f32>(2147483520.0), v, v <= vec4<f32>(2147483520.0));
  return vec4<i32>(select(vec4<f32>(-2147483648.0), hi, v >= vec4<f32>(-2147483648.0)));
}
`

const f2uClampText = `fn f2u_clamp(v: vec4<f32>) -> vec4<u32> {
  let hi = select(vec4<f32>(4294967040.0), v, v <= vec4<f32>(4294967040.0));
  return vec4<u32>(select(vec4<f32>(0.0), hi, v >= vec4<f32>(0.0)));
}
`

// WGSLOptions changes the WGSL text of a shader for the backend that compiles it. The zero value writes the
// text of VertexWGSLInputs and FragmentWGSL.
type WGSLOptions struct {
	// ForceRoundBits makes ROUND call round_bits in each shader, also in one without a loop. The MSL writer
	// of naga v0.22.8 writes round of WGSL as metal::round, which rounds a half away from zero: ROUND of 2.5
	// gives 3, and TGSI and WGSL want 2. round_bits does not depend on the rounding of the backend. The other
	// rounding opcodes keep the functions of WGSL in a shader without a loop.
	ForceRoundBits bool
	// UnorderedFloatNeq writes the float comparison "!=" of SNE and FSNE as "!(a == b)". The comparison of
	// WGSL is true when an operand is a NaN, and TGSI wants that result: FSNE of a NaN and itself is true.
	// The SPIR-V writer of naga v0.22.12 writes "!=" as OpFOrdNotEqual, which is false for a NaN. It writes
	// "==" as OpFOrdEqual, which is false for a NaN too, and "!" as OpLogicalNot, so the text of the option
	// is true for a NaN. The integer comparison of USNE keeps "!=".
	UnorderedFloatNeq bool
	// ClampFloatToInt clamps the float operand of F2I and F2U before converting to i32 or u32. The HLSL and
	// MSL writers of naga insert such clamps themselves, whereas the SPIR-V writer emits bare OpConvertFToS
	// and OpConvertFToU whose results for NaN and out-of-range floats are undefined in SPIR-V.
	ClampFloatToInt bool
}

// roundHelpers returns the functions that the code of s calls. A shader with a loop gets roundText when it
// holds an opcode that needs it. A shader without a loop gets trunc_bits and round_bits when
// o.ForceRoundBits is set and it holds a ROUND. With o.ClampFloatToInt, F2I and F2U add f2i_clamp and
// f2u_clamp.
func roundHelpers(s *Shader, o WGSLOptions) string {
	loop := hasLoop(s)
	var needRound, needForcedRound, needF2I, needF2U bool
	for _, in := range s.Code {
		if loop && (roundFuncs[in.Op] != "" || in.Op == "F2I") {
			needRound = true
		} else if !loop && o.ForceRoundBits && in.Op == "ROUND" {
			needForcedRound = true
		}
		if o.ClampFloatToInt {
			switch in.Op {
			case "F2I":
				needF2I = true
			case "F2U":
				needF2U = true
			}
		}
	}
	var out string
	switch {
	case needRound:
		out = roundText
	case needForcedRound:
		out = truncBitsText + roundBitsText
	}
	if needF2I {
		out += f2iClampText
	}
	if needF2U {
		out += f2uClampText
	}
	return out
}

// floatText is floatExpr with the functions of roundText in a shader with a loop. With the option
// ForceRoundBits, ROUND calls round_bits in each shader. With the option UnorderedFloatNeq, SNE compares
// with notEqualText.
func (w writer) floatText(op string, args []string) (string, error) {
	if name := roundFuncs[op]; name != "" && (w.loop || (w.roundBits && op == "ROUND")) {
		return name + args[0], nil
	}
	if w.unorderedNeq && op == "SNE" {
		return selectText("vec4<f32>(0.0)", "vec4<f32>(1.0)", notEqualText(args[0], args[1])), nil
	}
	return floatExpr(op, args)
}

// uintText is uintExpr with trunc_bits for F2I in a shader with a loop. The HLSL compiler replaces a
// conversion to a signed integer and back by its operand when it takes the operand for a whole number.
// With the option UnorderedFloatNeq, FSNE compares with notEqualText. USNE compares integers, so it keeps
// the text of uintExpr.
func (w writer) uintText(op string, args []string) (string, error) {
	if op == "F2I" {
		arg := args[0]
		if w.loop {
			arg = "trunc_bits" + arg
		}
		if w.clampF2I {
			return bitsText("f2i_clamp(" + arg + ")"), nil
		}
		if w.loop {
			return uintExpr(op, []string{arg})
		}
	}
	if op == "F2U" && w.clampF2I {
		return "f2u_clamp(" + args[0] + ")", nil
	}
	if w.unorderedNeq && op == "FSNE" {
		return selectText("vec4<u32>(0u)", "vec4<u32>(4294967295u)", notEqualText(args[0], args[1])), nil
	}
	return uintExpr(op, args)
}

// notEqualText returns the condition that is true where a differs from b or one of them is a NaN, without
// the operator "!=", see WGSLOptions.UnorderedFloatNeq.
func notEqualText(a, b string) string {
	return "!(" + a + " == " + b + ")"
}

// selectText returns no where cond is false, and yes where it is true.
func selectText(no, yes, cond string) string {
	return "select(" + no + ", " + yes + ", " + cond + ")"
}
