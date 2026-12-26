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
	"errors"
	"fmt"
)

// valueType is the type in which an opcode reads its sources or writes its result. A register holds
// 32 bits in each component. An opcode reads those bits as a float or an integer.
type valueType uint8

// The value types.
const (
	typeFloat valueType = iota // a 32-bit float
	typeUint                   // a 32-bit unsigned integer, also a bit pattern that moves as it is
	typeInt                    // a 32-bit signed integer
	typeNone                   // no result
)

// opType is the type of the sources and of the result of an opcode.
type opType struct{ src, dst valueType }

// opTypes lists the opcodes that read or write a type other than a float. The other opcodes read
// floats and write floats. The TGSI page of Gallium gives each type.
var opTypes = map[string]opType{
	"FSLT": {typeFloat, typeUint}, "FSEQ": {typeFloat, typeUint},
	"FSGE": {typeFloat, typeUint}, "FSNE": {typeFloat, typeUint},
	"UCMP": {typeUint, typeUint},
	"AND":  {typeUint, typeUint}, "OR": {typeUint, typeUint}, "UADD": {typeUint, typeUint},
	"SHL": {typeUint, typeUint}, "USHR": {typeUint, typeUint}, "UARL": {typeUint, typeUint},
	"ISLT": {typeInt, typeUint}, "ISGE": {typeInt, typeUint}, "IMIN": {typeInt, typeUint},
	"NOT": {typeUint, typeUint}, "XOR": {typeUint, typeUint}, "INEG": {typeUint, typeUint},
	"UMUL": {typeUint, typeUint}, "UMAD": {typeUint, typeUint}, "UDIV": {typeUint, typeUint}, "UMOD": {typeUint, typeUint},
	"UMAX": {typeUint, typeUint}, "UMIN": {typeUint, typeUint},
	"USLT": {typeUint, typeUint}, "USGE": {typeUint, typeUint}, "USEQ": {typeUint, typeUint}, "USNE": {typeUint, typeUint},
	"IABS": {typeInt, typeUint}, "ISSG": {typeInt, typeUint}, "IMAX": {typeInt, typeUint}, "ISHR": {typeInt, typeUint},
	"IDIV": {typeInt, typeUint}, "MOD": {typeInt, typeUint},
	"F2I": {typeFloat, typeUint}, "F2U": {typeFloat, typeUint},
	"I2F": {typeInt, typeFloat}, "U2F": {typeUint, typeFloat},
	"KILL_IF": {typeFloat, typeNone},
	"UIF":     {typeUint, typeNone},
	"ELSE":    {typeNone, typeNone}, "ENDIF": {typeNone, typeNone},
	"BGNLOOP": {typeNone, typeNone}, "BRK": {typeNone, typeNone}, "ENDLOOP": {typeNone, typeNone},
}

// refusedOps lists opcodes of the TGSI page that the translation refuses, with the reason. No
// recording and no shader captured from an Android 16 guest holds IF or CONT.
var refusedOps = map[string]string{
	"IF":   "a branch on a float value",
	"CONT": "a jump to the next iteration",
}

// noDestination lists the opcodes without a destination operand.
var noDestination = map[string]bool{
	"KILL_IF": true, "UIF": true, "ELSE": true, "ENDIF": true, "BGNLOOP": true, "BRK": true, "ENDLOOP": true,
}

// fragmentOnly lists the opcodes that only a fragment shader runs. A vertex shader has no pixel to
// discard and no neighbor pixels for a derivative.
var fragmentOnly = map[string]bool{"KILL_IF": true, "DDX": true, "DDY": true}

// typesOf returns the type of the sources and of the result of in. MOV without a sign, an absolute
// value, or _SAT moves the 32 bits of each component as they are.
func typesOf(in Inst) (src, dst valueType) {
	if in.Op == "MOV" && !in.Sat && !hasModifier(in.Src) {
		return typeUint, typeUint
	}
	if t, ok := opTypes[in.Op]; ok {
		return t.src, t.dst
	}
	return typeFloat, typeFloat
}

// hasModifier reports whether one of the sources has a sign or an absolute value.
func hasModifier(srcs []Operand) bool {
	for _, o := range srcs {
		if o.Neg || o.Abs {
			return true
		}
	}
	return false
}

// validateInst refuses an instruction that the recordings and the TGSI page do not define. A sign
// or an absolute value applies only to a float source. _SAT applies only to a float result. Only
// UARL writes ADDR, and UARL writes only ADDR. KILL_IF, DDX, and DDY are only for a fragment shader.
func validateInst(in Inst, vertex bool) error {
	if vertex && fragmentOnly[in.Op] {
		return fmt.Errorf("%s is only for a fragment shader", in.Op)
	}
	src, dst := typesOf(in)
	if in.Sat && dst != typeFloat {
		return fmt.Errorf("%s_SAT is not supported, the result is not a float", in.Op)
	}
	if src != typeFloat {
		for i, o := range in.Src {
			if o.Neg || o.Abs {
				return fmt.Errorf("%s takes no sign or absolute value on source %d, which is an integer", in.Op, i)
			}
		}
	}
	if noDestination[in.Op] {
		return nil
	}
	switch {
	case in.Op == "UARL" && in.Dst.File != FileAddr:
		return errors.New("UARL needs an ADDR destination")
	case in.Op != "UARL" && in.Dst.File == FileAddr:
		return errors.New("destination ADDR is only for UARL")
	}
	return nil
}
