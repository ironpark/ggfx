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
	"fmt"
	"strings"
)

// maxDepth is the largest number of nested UIF and BGNLOOP blocks. It bounds the size of the WGSL
// text. It does not bound the time of the HLSL compiler, which about doubles for each nested loop.
const maxDepth = 32

// maxLoopIterations is the budget of loop iterations of one shader invocation. All loops of the
// invocation share it, and nothing resets it. When the budget is spent, each open loop ends at the
// start of its next iteration, as BRK ends it. So one invocation runs at most maxLoopIterations
// iterations of all its loops together.
const maxLoopIterations = 65536

// loopCounter is the name of the counter of the iterations that all loops of an invocation share.
const loopCounter = "lc"

// labelOps lists the opcodes after which Mesa writes a label, such as ":5". The label is the number
// of an instruction. The translation does not use it, because the blocks give the structure.
var labelOps = map[string]bool{"UIF": true, "ELSE": true, "BGNLOOP": true, "ENDLOOP": true}

// block is one open UIF or BGNLOOP block.
type block struct {
	op      string // UIF or BGNLOOP
	inst    int    // the number of the instruction that opens the block
	hasElse bool   // an ELSE of this UIF is read
}

// blocks holds the open blocks before an instruction, the outer block first.
type blocks struct {
	open  []block
	loops int // the number of open BGNLOOP blocks
}

// step applies instruction number i, with opcode op, to the open blocks. It refuses an ELSE or an
// ENDIF without an open UIF, and an ENDLOOP without an open BGNLOOP. It refuses a block end that does
// not close the inner block, a second ELSE, and a BRK or a CONT outside a loop. It also refuses a DDX
// or a DDY inside a loop, an END with an open block, and a nesting depth above maxDepth.
func (b *blocks) step(i int, op string) error {
	switch op {
	case "UIF", "BGNLOOP":
		if len(b.open) == maxDepth {
			return fmt.Errorf("nesting depth %d is above %d", maxDepth+1, maxDepth)
		}
		b.open = append(b.open, block{op: op, inst: i})
		if op == "BGNLOOP" {
			b.loops++
		}
	case "ELSE":
		inner, err := b.inner(op, "UIF")
		if err != nil {
			return err
		}
		if inner.hasElse {
			return fmt.Errorf("the UIF of instruction %d has a second ELSE", inner.inst)
		}
		b.open[len(b.open)-1].hasElse = true
	case "ENDIF", "ENDLOOP":
		want := "UIF"
		if op == "ENDLOOP" {
			want = "BGNLOOP"
		}
		if _, err := b.inner(op, want); err != nil {
			return err
		}
		b.open = b.open[:len(b.open)-1]
		if op == "ENDLOOP" {
			b.loops--
		}
	case "BRK", "CONT":
		if b.loops == 0 {
			return fmt.Errorf("%s is outside a loop", op)
		}
	case "DDX", "DDY":
		// A derivative reads the values of the other pixels of a 2 x 2 quad. The pixels of a quad can
		// leave a loop after different iterations, so a neighbor can have no value to read.
		if loop, ok := b.innerLoop(); ok {
			return fmt.Errorf("%s inside the BGNLOOP of instruction %d is not supported: "+
				"the pixels of a quad can leave a loop after different iterations", op, loop.inst)
		}
	case "END":
		if len(b.open) > 0 {
			inner := b.open[len(b.open)-1]
			return fmt.Errorf("END leaves the %s of instruction %d open", inner.op, inner.inst)
		}
	}
	return nil
}

// inner returns the inner open block, which must open with want.
func (b *blocks) inner(op, want string) (block, error) {
	if len(b.open) == 0 {
		return block{}, fmt.Errorf("%s has no open %s", op, want)
	}
	inner := b.open[len(b.open)-1]
	if inner.op != want {
		return block{}, fmt.Errorf("%s does not match the %s of instruction %d", op, inner.op, inner.inst)
	}
	return inner, nil
}

// innerLoop returns the inner open BGNLOOP block, if a loop is open.
func (b *blocks) innerLoop() (block, bool) {
	for i := len(b.open) - 1; i >= 0; i-- {
		if b.open[i].op == "BGNLOOP" {
			return b.open[i], true
		}
	}
	return block{}, false
}

// closed refuses an open block after the last instruction.
func (b *blocks) closed() error {
	if len(b.open) > 0 {
		inner := b.open[len(b.open)-1]
		return fmt.Errorf("the %s of instruction %d is not closed", inner.op, inner.inst)
	}
	return nil
}

// indent returns the nesting depth of the statements of an instruction with opcode op, after step
// applied it. UIF, BGNLOOP, and ELSE stand at the depth of the block that they open or continue.
func (b *blocks) indent(op string) int {
	switch op {
	case "UIF", "BGNLOOP", "ELSE":
		return len(b.open) - 1
	}
	return len(b.open)
}

// cutLabel removes the label at the end of the operands of a block opcode, such as ":5" in
// "TEMP[0].xxxx :5". The label stands first or after a blank. A missing label is accepted.
func cutLabel(operands string) (string, error) {
	i := strings.LastIndexByte(operands, ':')
	if i < 0 || (i > 0 && operands[i-1] != ' ') {
		return operands, nil
	}
	label := operands[i:]
	if !isDigits(label[1:]) {
		return "", fmt.Errorf("label %q is not a number", label)
	}
	if _, err := parseIndex(label[1:]); err != nil {
		return "", fmt.Errorf("label %q is above %d", label, maxIndex)
	}
	return strings.TrimRight(operands[:i], " "), nil
}

// hasLoop reports whether the code of s holds a BGNLOOP.
func hasLoop(s *Shader) bool {
	for _, in := range s.Code {
		if in.Op == "BGNLOOP" {
			return true
		}
	}
	return false
}

// flowText writes the statement of a block opcode. UIF reads the 32 bits of x of its source cond,
// as the TGSI page defines it. Each iteration of a loop ends the loop when the shared counter is at
// maxLoopIterations, and then adds 1 to the counter. BGNLOOP does not set the counter. CONT goes to the
// start of the loop, so each iteration that it begins counts too.
func flowText(op, cond string) string {
	switch op {
	case "UIF":
		return "  if (" + cond + ".x != 0u) {\n"
	case "ELSE":
		return "  } else {\n"
	case "BGNLOOP":
		return fmt.Sprintf("  loop {\n    if (%s >= %du) { break; }\n    %s += 1u;\n",
			loopCounter, maxLoopIterations, loopCounter)
	case "BRK":
		return "  break;\n"
	case "CONT":
		return "  continue;\n"
	}
	return "  }\n"
}

// indentText adds two blanks for each level of depth at the start of each line of text.
func indentText(text string, depth int) string {
	if depth == 0 || text == "" {
		return text
	}
	pad := strings.Repeat("  ", depth)
	return pad + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n"+pad) + "\n"
}
