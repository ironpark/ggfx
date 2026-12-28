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

package virgl

import (
	"fmt"
	"math"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/d3d11"
	"github.com/ironpark/ggfx/virgl/proto"
)

// Paths of the recordings of the scenes of branches, loops, and derivatives.
const (
	limitedBranch = "testdata/limited/branch.stream"
	limitedLoop   = "testdata/limited/loop.stream"
	limitedDeriv  = "testdata/limited/deriv.stream"
)

// TestBranchStream replays the scene of branches on each device. The scene has UIF and ELSE with a
// uniform and with a varying condition, and a discard inside a branch. It also has nested branches
// and samples inside branches. Each pixel must equal the pixel of virgl_test_server.
func TestBranchStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		replayScene(t, d, limitedBranch, 1, exactTolerance)
	})
}

// TestLoopStream replays the scene of loops on each device. The scene has nested loops with BRK, and
// a loop with a bound that differs between pixels and a sample inside it. It also has a discard
// inside a loop. Each pixel must equal the pixel of virgl_test_server.
func TestLoopStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		replayScene(t, d, limitedLoop, 1, exactTolerance)
	})
}

// TestDerivStream replays the scene of DDX and DDY on each device. The scene draws into a framebuffer
// object with a positive viewport scale y and into a pbuffer with a negative one. Mesa multiplies the
// operand of DDY by -1 for the pbuffer, so DDY gives the same pixels for both. Each pixel of both
// reads must equal the pixel of virgl_test_server.
func TestDerivStream(t *testing.T) {
	forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
		replayScene(t, d, limitedDeriv, 2, exactTolerance)
	})
}

// flowConsts holds the conditions all bits, 1, the sign bit, and 0 in CONST[0]. CONST[1] holds the
// words of the results and the iteration counts 3 and 2.
var flowConsts = [8][4]uint32{
	{allBits, 1, signBit, 0},
	{wordA, wordB, 3, 2},
}

// branchCases hold programs with UIF and ELSE. UIF takes the branch when the 32 bits of x are not 0.
// As floats, 1 is a subnormal that a GPU can flush to 0, and the sign bit is -0.0, which equals 0.
var branchCases = []bitsCase{
	{name: "UIF all bits", body: []string{"MOV TEMP[0], CONST[1].yyyy", "UIF CONST[0].xxxx", "MOV TEMP[0], CONST[1].xxxx", "ENDIF"},
		want: wordA},
	{name: "UIF 1", body: []string{"MOV TEMP[0], CONST[1].yyyy", "UIF CONST[0].yyyy", "MOV TEMP[0], CONST[1].xxxx", "ENDIF"},
		want: wordA},
	{name: "UIF sign bit", body: []string{"MOV TEMP[0], CONST[1].yyyy", "UIF CONST[0].zzzz", "MOV TEMP[0], CONST[1].xxxx", "ENDIF"},
		want: wordA},
	{name: "UIF 0", body: []string{"MOV TEMP[0], CONST[1].yyyy", "UIF CONST[0].wwww", "MOV TEMP[0], CONST[1].xxxx", "ENDIF"},
		want: wordB},
	{name: "UIF reads x", body: []string{"MOV TEMP[0], CONST[1].yyyy", "UIF CONST[0].wxxx", "MOV TEMP[0], CONST[1].xxxx", "ENDIF"},
		want: wordB},
	{name: "ELSE after all bits", body: []string{"UIF CONST[0].xxxx", "MOV TEMP[0], CONST[1].xxxx", "ELSE",
		"MOV TEMP[0], CONST[1].yyyy", "ENDIF"}, want: wordA},
	{name: "ELSE after 0", body: []string{"UIF CONST[0].wwww", "MOV TEMP[0], CONST[1].xxxx", "ELSE",
		"MOV TEMP[0], CONST[1].yyyy", "ENDIF"}, want: wordB},
	{name: "nested", body: []string{"MOV TEMP[0], CONST[0].wwww", "UIF CONST[0].xxxx", "UIF CONST[0].wwww",
		"MOV TEMP[0], CONST[1].xxxx", "ELSE", "MOV TEMP[0], CONST[1].yyyy", "ENDIF", "ELSE",
		"MOV TEMP[0], CONST[1].zzzz", "ENDIF"}, want: wordB},
}

// breakAt returns the lines that end the loop when TEMP[k].x is at or above the count of CONST[1].c.
func breakAt(k, c string) []string {
	return []string{"ISGE TEMP[1], TEMP[" + k + "].xxxx, CONST[1]." + c + c + c + c, "UIF TEMP[1].xxxx", "BRK", "ENDIF"}
}

// spentBudget holds an outer loop that ends with BRK after 2 iterations and an inner loop without
// BRK. TEMP[0].x counts the iterations of the inner loop, and TEMP[2].x counts those of the outer loop.
var spentBudget = slicesConcat(slicesConcat(
	[]string{"MOV TEMP[0], CONST[0].wwww", "MOV TEMP[2], CONST[0].wwww", "BGNLOOP"}, breakAt("2", "w")),
	[]string{"BGNLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP", "UADD TEMP[2], TEMP[2], CONST[0].yyyy", "ENDLOOP"})

// loopCases hold programs with BGNLOOP, BRK, CONT, and ENDLOOP. TEMP[0].x counts the iterations. All loops
// of one invocation share a budget of 65536 iterations. When the budget is spent, each open loop ends
// at the start of its next iteration, as BRK ends it. GL defines no result for a loop that does not
// end. So this rule is the oracle of the cases that spend the budget.
var loopCases = []bitsCase{
	{name: "loop without BRK", body: []string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP",
		"UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}, want: 65536},
	{name: "BRK after 3", body: slicesConcat(slicesConcat([]string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP"}, breakAt("0", "z")),
		[]string{"UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}), want: 3},
	// The first iteration of the outer loop spends 1 of the budget, and the inner loop spends the
	// other 65535. The second iteration of the outer loop finds the budget spent, so its BRK never runs.
	{name: "inner loop without BRK, twice", body: spentBudget, want: 65535},
	{name: "outer loop of an inner loop without BRK", body: slicesConcat(spentBudget, []string{"MOV TEMP[0], TEMP[2]"}),
		want: 1},
	// The first loop spends the budget, so the second loop ends before its first iteration.
	{name: "loop after a loop", body: slicesConcat(slicesConcat(
		[]string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP",
			"MOV TEMP[2], CONST[0].wwww", "BGNLOOP"}, breakAt("2", "z")),
		[]string{"UADD TEMP[2], TEMP[2], CONST[0].yyyy", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}),
		want: 65536},
	{name: "BRK ends the inner loop", body: slicesConcat(slicesConcat([]string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP"},
		breakAt("0", "z")), []string{"BGNLOOP", "BRK", "ENDLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}), want: 3},
	// TEMP[2].x counts the iterations. CONT leaves out the second UADD of TEMP[0] in the first two of three
	// iterations, so TEMP[0].x is 1 + 1 + 2.
	{name: "CONT after 2 of 3", body: slicesConcat(slicesConcat(
		[]string{"MOV TEMP[0], CONST[0].wwww", "MOV TEMP[2], CONST[0].wwww", "BGNLOOP"}, breakAt("2", "z")),
		[]string{"UADD TEMP[2], TEMP[2], CONST[0].yyyy", "UADD TEMP[0], TEMP[0], CONST[0].yyyy",
			"ISGE TEMP[1], CONST[1].wwww, TEMP[2].xxxx", "UIF TEMP[1].xxxx", "CONT", "ENDIF",
			"UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}), want: 4},
	{name: "CONT without BRK", body: []string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP",
		"UADD TEMP[0], TEMP[0], CONST[0].yyyy", "CONT", "ENDLOOP"}, want: 65536},
	// CONT belongs to the inner loop, which it runs until the budget is spent. So the UADD after the inner
	// loop runs one time, and the outer loop then ends.
	{name: "CONT of the inner loop", body: []string{"MOV TEMP[0], CONST[0].wwww", "BGNLOOP",
		"BGNLOOP", "CONT", "ENDLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP"}, want: 1},
}

// threeLoops holds three nested loops without BRK. Each loop adds 1 to TEMP[0].x in each of its
// iterations. So TEMP[0].x counts the iterations of all three loops, which is the whole budget.
var threeLoops = bitsCase{name: "three nested loops without BRK", body: []string{"MOV TEMP[0], CONST[0].wwww",
	"BGNLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy",
	"BGNLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy",
	"BGNLOOP", "UADD TEMP[0], TEMP[0], CONST[0].yyyy", "ENDLOOP", "ENDLOOP", "ENDLOOP"}, want: 65536}

// withConsts returns the cases with the constants consts.
func withConsts(cases []bitsCase, consts [8][4]uint32) []bitsCase {
	out := make([]bitsCase, len(cases))
	for i, c := range cases {
		c.consts = consts
		out[i] = c
	}
	return out
}

// TestShaderBranches runs each branch program in both stages and compares all 32 bits of the result.
func TestShaderBranches(t *testing.T) {
	runBitsCases(t, withConsts(branchCases, flowConsts))
}

// TestShaderLoops runs each loop program in both stages and compares the count of iterations. The
// case threeLoops runs last, and only when the other cases pass. With a counter for each loop level,
// it runs 65536 x 65536 x 65536 iterations, and the test stops only at its timeout.
func TestShaderLoops(t *testing.T) {
	runBitsCases(t, withConsts(loopCases, flowConsts))
	if t.Failed() {
		t.Logf("the case %q does not run, because another loop case failed", threeLoops.name)
		return
	}
	runBitsCases(t, withConsts([]bitsCase{threeLoops}, flowConsts))
}

// roundConsts are flowConsts with the step 0.25 in CONST[2].x.
var roundConsts = [8][4]uint32{flowConsts[0], flowConsts[1], {f32(0.25)}}

// roundBody returns a program with an outer loop of 2 iterations and an inner loop of 3 iterations.
// Each inner iteration adds 0.25 to TEMP[4].x, which starts at 0. So TEMP[4].x is 0.25, 0.5, 0.75, 1, 1.25,
// and 1.5. The program runs inner in each inner iteration, outer in each outer iteration, and after at the
// end. These lines add to the sum TEMP[0].x. The start values are immediates, because the compiler must know
// them to make its wrong assumption.
func roundBody(inner, outer, after []string) []string {
	body := []string{"MOV TEMP[0], IMM[3]", "MOV TEMP[4], IMM[3]", "MOV TEMP[2], IMM[3]", "BGNLOOP"}
	body = append(append(body, breakAt("2", "w")...), "MOV TEMP[3], IMM[3]", "BGNLOOP")
	body = append(append(body, breakAt("3", "z")...), "ADD TEMP[4], TEMP[4], CONST[2].xxxx")
	body = append(append(body, inner...), "UADD TEMP[3], TEMP[3], CONST[0].yyyy", "ENDLOOP")
	body = append(append(body, outer...), "UADD TEMP[2], TEMP[2], CONST[0].yyyy", "ENDLOOP")
	return append(body, after...)
}

// TestShaderRoundInLoops rounds a value that nested loops change. The optimizer of the HLSL compiler takes
// such a value for a whole number and removes the rounding, so the translation rounds on the bits.
// The cases cover each opcode that rounds, and each place: the inner loop, the outer loop, and after both.
func TestShaderRoundInLoops(t *testing.T) {
	sum := func(insts ...string) []string { return append(insts, "ADD TEMP[0], TEMP[0], TEMP[5]") }
	floor := sum("FLR TEMP[5], TEMP[4]")
	cases := []bitsCase{
		{name: "FLR", body: roundBody(floor, nil, nil), want: f32(0 + 0 + 0 + 1 + 1 + 1)},
		{name: "FRC", body: roundBody(sum("FRC TEMP[5], TEMP[4]"), nil, nil), want: f32(0.25 + 0.5 + 0.75 + 0 + 0.25 + 0.5)},
		{name: "TRUNC", body: roundBody(sum("TRUNC TEMP[5], TEMP[4]"), nil, nil), want: f32(0 + 0 + 0 + 1 + 1 + 1)},
		{name: "CEIL", body: roundBody(sum("CEIL TEMP[5], TEMP[4]"), nil, nil), want: f32(1 + 1 + 1 + 1 + 2 + 2)},
		{name: "ROUND", body: roundBody(sum("ROUND TEMP[5], TEMP[4]"), nil, nil), want: f32(0 + 0 + 1 + 1 + 1 + 2)},
		{name: "F2I", body: roundBody(sum("F2I TEMP[5], TEMP[4]", "I2F TEMP[5], TEMP[5]"), nil, nil), want: f32(0 + 0 + 0 + 1 + 1 + 1)},
		{name: "F2U", body: roundBody(sum("F2U TEMP[5], TEMP[4]", "U2F TEMP[5], TEMP[5]"), nil, nil), want: f32(0 + 0 + 0 + 1 + 1 + 1)},
		{name: "FLR in the outer loop", body: roundBody(nil, floor, nil), want: f32(0 + 1)},
		{name: "FLR after the loops", body: roundBody(nil, nil, floor), want: f32(1)},
		// The inner loop has no BRK, so it spends the budget, and the outer loop runs one time. TEMP[4].x is
		// 0.25 then, each F2I gives 0, and the sum stays 0. This case fails for a repair that only hides the operand
		// from the optimizer, with an OR of a 0 that the compiler does not know.
		{name: "F2I in a loop without BRK", body: []string{"MOV TEMP[0], IMM[3]", "MOV TEMP[4], IMM[3]", "F2I TEMP[5], TEMP[0]",
			"BGNLOOP", "UCMP TEMP[3], TEMP[5], IMM[4].yyyy, IMM[4].xxxx", "ADD TEMP[4], TEMP[4], TEMP[3]",
			"ADD TEMP[2], TEMP[0], TEMP[4]",
			"BGNLOOP", "F2I TEMP[5], TEMP[2]", "I2F TEMP[3], TEMP[5]", "ADD TEMP[0], TEMP[0], TEMP[3]", "ENDLOOP",
			"ENDLOOP"}, want: f32(0)},
	}
	for i := range cases {
		cases[i].imms = []string{"UINT32 {0, 0, 0, 0}", "FLT32 {0.25, 1, 0, 0}"} // IMM[3] and IMM[4]
	}
	runBitsCases(t, withConsts(cases, roundConsts))
}

// roundValues are the operands of TestShaderRoundBits: both zeros, values around each half, the largest value
// with a fraction, and a whole number above the range of an integer.
var roundValues = [16]float32{
	0, float32(math.Copysign(0, -1)), 0.25, -0.25, 0.5, -0.5, 0.49999997, 1,
	1.5, -1.5, 2.5, -3.75, 3.9999998, 8388607.5, -8388607.5, 6442450944,
}

// roundBitsCase returns a program that runs op on roundValues in a loop. The result has all bits set when
// each of the 16 results has the bits that want gives for its operand.
func roundBitsCase(op string, want func(float64) uint32) bitsCase {
	c := bitsCase{name: op, body: []string{"MOV TEMP[0], IMM[3]", "BGNLOOP"}, want: allBits,
		imms: []string{"UINT32 {4294967295, 4294967295, 4294967295, 4294967295}"}}
	for i := range 4 {
		for j := range 4 {
			v := roundValues[4*i+j]
			c.consts[i][j], c.consts[4+i][j] = math.Float32bits(v), want(float64(v))
		}
		c.body = append(c.body, fmt.Sprintf("%s TEMP[1], CONST[%d]", op, i),
			fmt.Sprintf("USEQ TEMP[1], TEMP[1], CONST[%d]", 4+i), "AND TEMP[0], TEMP[0], TEMP[1]")
	}
	c.body = append(c.body, "BRK", "ENDLOOP", "AND TEMP[0], TEMP[0].xyyy, TEMP[0].zwww", "AND TEMP[0], TEMP[0].xxxx, TEMP[0].yyyy")
	return c
}

// TestShaderRoundBits compares all bits of each rounding opcode in a loop with the package math. ROUND rounds
// a half to the even number. F2I gives the largest float below 2^31 for a larger value.
func TestShaderRoundBits(t *testing.T) {
	bits := func(f func(float64) float64) func(float64) uint32 {
		return func(v float64) uint32 { return f32(float32(f(v))) }
	}
	runBitsCases(t, []bitsCase{
		roundBitsCase("FLR", bits(math.Floor)),
		roundBitsCase("FRC", bits(func(v float64) float64 { return v - math.Floor(v) })),
		roundBitsCase("TRUNC", bits(math.Trunc)),
		roundBitsCase("CEIL", bits(math.Ceil)),
		roundBitsCase("ROUND", bits(math.RoundToEven)),
		roundBitsCase("F2I", func(v float64) uint32 { return uint32(int32(min(v, 2147483520))) }),
	})
}

// Sampler state words S0 with GL_REPEAT and without a mipmap filter.
const (
	linearMinS0 = 0x31200 // min filter GL_LINEAR, mag filter GL_NEAREST
	linearS0    = 0x33200 // min and mag filter GL_LINEAR
)

// levelFS returns a fragment shader that moves its coordinates by 1/64 in u and samples unit 0 with
// the lines body. The body reads TEMP[1] and writes TEMP[0], which becomes the color.
func levelFS(body ...string) string {
	insts := slicesConcat([]string{"ADD TEMP[1].xy, IN[0].xyyy, IMM[0].xyyy"}, body)
	return shaderText([]string{
		"FRAG",
		"DCL IN[0].xy, GENERIC[0], PERSPECTIVE",
		"DCL OUT[0], COLOR",
		"DCL SAMP[0]",
		"DCL SVIEW[0], 2D, FLOAT",
		"DCL TEMP[0..1]",
		"IMM[0] FLT32 {0.015625, 0, 0, 0}",
		"IMM[1] UINT32 {4294967295, 0, 0, 0}",
	}, append(insts, "MOV OUT[0], TEMP[0]"), "")
}

// TestShaderSampleLevel draws a 16 x 16 texture into the 8 x 8 target, so the sample minifies by 2.
// Even columns have red 0, and odd columns have red 200. Each pixel samples at 1/4 texel right of the
// edge between an even and an odd column. A sample with the derivatives uses the min filter: the
// linear filter gives 3/4 of 200, which is 150. TEX keeps the derivatives outside a loop and inside a
// branch. Inside a loop, TEX reads level 0, which uses the mag filter: the nearest texel gives 200.
// OpenGL gives 150 there. The two differ only when the min and the mag filter differ.
func TestShaderSampleLevel(t *testing.T) {
	data := make([]byte, 16*16*4)
	for i := range 16 * 16 {
		red := byte(0)
		if i%2 == 1 {
			red = 200
		}
		copy(data[4*i:], []byte{red, 50, 0, 255})
	}
	shaders := []struct {
		name string
		fs   string
		loop bool
	}{
		{"outside a loop", levelFS("TEX TEMP[0], TEMP[1], SAMP[0], 2D"), false},
		{"inside a branch", levelFS("MOV TEMP[0], IMM[0].yyyy", "UIF IMM[1].xxxx", "TEX TEMP[0], TEMP[1], SAMP[0], 2D", "ENDIF"), false},
		{"inside a loop", levelFS("BGNLOOP", "TEX TEMP[0], TEMP[1], SAMP[0], 2D", "BRK", "ENDLOOP"), true},
	}
	samplers := []struct {
		name       string
		s0         uint32
		min, level byte // red with the derivatives, and red of level 0
	}{
		{"min linear, mag nearest", linearMinS0, 150, 200},
		{"min and mag linear", linearS0, 150, 150},
		{"min and mag nearest", nearestRepeatS0, 200, 200},
	}
	for _, s := range samplers {
		for _, sh := range shaders {
			t.Run(s.name+" "+sh.name, func(t *testing.T) {
				forEachShaderDevice(t, func(t *testing.T, d *d3d11.Device3D) {
					dec := newDecoder(d)
					t.Cleanup(dec.Close)
					slot := quadSlot{args: texArgs(4, proto.FormatR8G8B8A8Unorm, 16, 16), data: data,
						swizzle: identitySwizzleWord, s0: s.s0}
					red := s.min
					if sh.loop {
						red = s.level
					}
					wantImage(t, sh.name, drawTexturedSlots(t, dec, sh.fs, slot), 8, func(_, _ int) [4]byte {
						return [4]byte{red, 50, 0, 255}
					}, 0)
				})
			})
		}
	}
}
