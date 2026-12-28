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

package d3d11

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// optionCompiles returns a Compile option that records each call in calls and compiles with compile.
func optionCompiles(calls *[]compileCall, compile func(src, entry, target string) ([]byte, error)) func(src, entry, target string) ([]byte, error) {
	return func(src, entry, target string) ([]byte, error) {
		*calls = append(*calls, compileCall{src: src, entry: entry, target: target})
		return compile(src, entry, target)
	}
}

// builtinStages are the stages of the two built-in draws: the depth and stencil clear, and the copy
// with a flip or a swap.
var builtinStages = []compileCall{
	{src: depthClearHLSL, entry: "vsMain", target: "vs_5_0"},
	{src: depthClearHLSL, entry: "psMain", target: "ps_5_0"},
	{src: copyHLSL, entry: "vsMain", target: "vs_5_0"},
	{src: copyHLSL, entry: "psMain", target: "ps_5_0"},
}

// TestDevice3DCompileOption verifies that a device with the option Compile compiles each stage through
// the option. The stages are those of a pipeline, of the depth clear, and of the copy with a flip. Each
// stage reaches the option once, and each draw writes its pixels.
func TestDevice3DCompileOption(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		var calls []compileCall
		opts.Compile = optionCompiles(&calls, CompileStage)
		d := openResourceDevice(t, opts)

		p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
		drawTriangleWith(t, d, "the pipeline of the option", p, triangleWant(false))
		tex := newDepthTexture(t, d, 16, 8, gpu3d.UsageDepthStencil)
		requireDepthBits(t, "the depth texture of the option", tex, depthBits(0, 0))
		runCopy(t, d, gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, image.Rect(12, 16, 36, 36), image.Pt(8, 4), true)
		mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))

		want := append([]compileCall{
			{src: drawVertexSource, entry: "main", target: "vs_5_0"},
			{src: drawPixelHLSL, entry: "main", target: "ps_5_0"},
		}, builtinStages...)
		if !slices.Equal(calls, want) {
			t.Errorf("the option got %d compiles %v, want the %d stages %v", len(calls), stageNames(calls), len(want), stageNames(want))
		}
	})
}

// TestDevice3DCompileOptionRefuses verifies that the device compiles no stage in its own process when it
// has the option Compile. The option refuses each compile, so the pipeline, the depth texture, and the
// copy with a flip fail with the error of the option.
func TestDevice3DCompileOptionRefuses(t *testing.T) {
	var calls []compileCall
	refuse := func(string, string, string) ([]byte, error) {
		return nil, fmt.Errorf("test compiler: %w", gpu3d.ErrCompilerUnavailable)
	}
	d := openResourceDevice(t, Device3DOptions{WARP: true, Compile: optionCompiles(&calls, refuse)})

	if p, err := d.NewPipeline(drawPipelineDesc(drawPixelHLSL)); err == nil {
		p.Close()
		t.Error("NewPipeline compiled a stage, although the option refused it")
	} else if !strings.Contains(err.Error(), "test compiler") {
		t.Errorf("NewPipeline: error %q, want the error of the option", err)
	}
	desc := gpu3d.TextureDesc{Width: 16, Height: 8, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}
	if tex, err := d.NewTexture(desc); err == nil {
		tex.Close()
		t.Error("NewTexture cleared a depth texture, although the option refused the stages of the clear")
	} else if !strings.Contains(err.Error(), "test compiler") {
		t.Errorf("NewTexture of a depth texture: error %q, want the error of the option", err)
	}
	src := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: copyUsage})
	dst := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: copyUsage})
	c := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 8, 8), FlipY: true}
	if err := d.CopyTexture(c); err == nil {
		t.Error("CopyTexture with a flip drew, although the option refused the stages of the copy")
	} else if !strings.Contains(err.Error(), "test compiler") {
		t.Errorf("CopyTexture with a flip: error %q, want the error of the option", err)
	}
	if len(calls) != 3 {
		t.Errorf("the option got %d compiles %v, want one for each of the three users", len(calls), stageNames(calls))
	}
}

// TestDevice3DBuiltinFailureNotRecorded verifies that the device does not record a failed compile of a
// built-in stage. The option fails the first compile of each stage and compiles each later call. So the
// first depth clear and the first copy with a flip fail. The second of each compiles again and draws.
func TestDevice3DBuiltinFailureNotRecorded(t *testing.T) {
	var calls []compileCall
	failed := map[compileCall]bool{}
	failFirst := func(src, entry, target string) ([]byte, error) {
		c := compileCall{src: src, entry: entry, target: target}
		if !failed[c] {
			failed[c] = true
			return nil, errors.New("test compiler: the compiler process ended during the compile")
		}
		return CompileStage(src, entry, target)
	}
	d := openResourceDevice(t, Device3DOptions{WARP: true, Compile: optionCompiles(&calls, failFirst)})

	desc := gpu3d.TextureDesc{Width: 16, Height: 8, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}
	if tex, err := d.NewTexture(desc); err == nil {
		tex.Close()
		t.Fatal("the first depth texture cleared, although the option failed the stages of the clear")
	}
	// The vertex stage of the clear failed, so the pixel stage did not compile yet. It fails now.
	if tex, err := d.NewTexture(desc); err == nil {
		tex.Close()
		t.Fatal("the second depth texture cleared, although the option failed the pixel stage of the clear")
	}
	tex := newDepthTexture(t, d, 16, 8, gpu3d.UsageDepthStencil)
	requireDepthBits(t, "the depth texture after two failed clears", tex, depthBits(0, 0))

	src := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: copyUsage})
	dst := mustTexture(t, d, gpu3d.TextureDesc{Width: drawSize, Height: drawSize, Format: gpu3d.FormatRGBA8, Usage: copyUsage})
	c := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 8, 8), FlipY: true}
	for i := range 2 {
		if err := d.CopyTexture(c); err == nil {
			t.Fatalf("copy %d with a flip drew, although the option failed a stage of the copy", i)
		}
	}
	runCopy(t, d, gpu3d.FormatRGBA8, gpu3d.FormatRGBA8, image.Rect(12, 16, 36, 36), image.Pt(8, 4), true)

	for _, stage := range builtinStages {
		if n := len(slices.DeleteFunc(slices.Clone(calls), func(c compileCall) bool { return c != stage })); n != 2 {
			t.Errorf("the built-in stage %s:%s compiled %d times, want 2: the device recorded its failure", stage.target, stage.entry, n)
		}
	}
}

// stageNames returns the target and the entry point of each call, for a test message.
func stageNames(calls []compileCall) []string {
	names := make([]string, len(calls))
	for i, c := range calls {
		names[i] = c.target + ":" + c.entry
	}
	return names
}

// brokenTwoEntryHLSL fails to compile with each of its two entry points and with each target. The
// compiler reads the whole text, so each compile reports the first error of the text.
const brokenTwoEntryHLSL = `
float4 main() : SV_Target {
	return notDeclared;
}

float4 other() : SV_Target {
	return alsoNotDeclared;
}
`

// failPipeline creates a pipeline from desc, requires an error, and returns it.
func failPipeline(t *testing.T, d *Device3D, what string, desc gpu3d.PipelineDesc) error {
	t.Helper()

	p, err := d.NewPipeline(desc)
	if err == nil {
		p.Close()
		t.Fatalf("%s: no error", what)
	}
	return err
}

// TestDevice3DFailureRecord verifies that a failed text compiles once. The second pipeline with that
// text gets the same error text without a compile. Another entry point or another target compiles.
func TestDevice3DFailureRecord(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		log := recordCompiles(d)
		first := failPipeline(t, d, "the first pipeline of the broken text", drawPipelineDesc(brokenTwoEntryHLSL))
		second := failPipeline(t, d, "the second pipeline of the broken text", drawPipelineDesc(brokenTwoEntryHLSL))
		requireCompiles(t, log, brokenTwoEntryHLSL, "main", "ps_5_0", 1)
		requireCompiles(t, log, drawVertexSource, "main", "vs_5_0", 1)
		if !strings.Contains(first.Error(), "notDeclared") {
			t.Errorf("the first error %q does not hold the text of the compiler", first)
		}
		if first.Error() != second.Error() {
			t.Errorf("the second error %q differs from the first error %q", second, first)
		}

		other := drawPipelineDesc(brokenTwoEntryHLSL)
		other.FragmentEntry = "other"
		failPipeline(t, d, "the broken text with the entry other", other)
		requireCompiles(t, log, brokenTwoEntryHLSL, "other", "ps_5_0", 1)

		vertex := drawPipelineDesc(drawPixelHLSL)
		vertex.VertexSource = brokenTwoEntryHLSL
		failPipeline(t, d, "the broken text as a vertex stage", vertex)
		requireCompiles(t, log, brokenTwoEntryHLSL, "main", "vs_5_0", 1)
		requireCompiles(t, log, brokenTwoEntryHLSL, "main", "ps_5_0", 1)
	})
}

// failStage gets the bytecode of the pixel entry main of src, requires an error, and returns it.
func failStage(t *testing.T, d *Device3D, src string) error {
	t.Helper()

	code, err := d.stageBytecode(src, "main", "ps_5_0")
	if err == nil {
		t.Fatalf("stageBytecode(%q) gave %d bytes, want an error", src, len(code))
	}
	return err
}

// TestDevice3DFailureRecordEntryBound fills the record with maxFailedCompiles texts and adds one more.
// The least recently used text then compiles again, and the text that was used last does not. Close
// empties the record.
func TestDevice3DFailureRecordEntryBound(t *testing.T) {
	d := newTestDevice3D(t)
	d.compile = func(src, _, _ string) ([]byte, error) { return nil, fmt.Errorf("fake compiler: %s fails", src) }
	log := recordCompiles(d)
	text := func(i int) string { return fmt.Sprintf("stage %d", i) }

	for i := range maxFailedCompiles {
		failStage(t, d, text(i))
	}
	// A use of text 0 makes text 1 the least recently used text.
	if err := failStage(t, d, text(0)); err.Error() != "fake compiler: stage 0 fails" {
		t.Errorf("the recorded error of text 0 is %q", err)
	}
	if n := log.total(); n != maxFailedCompiles {
		t.Fatalf("%d failed texts compiled %d times, want %d", maxFailedCompiles, n, maxFailedCompiles)
	}

	failStage(t, d, text(maxFailedCompiles))
	failStage(t, d, text(0))
	requireCompiles(t, log, text(0), "main", "ps_5_0", 1)
	failStage(t, d, text(1))
	requireCompiles(t, log, text(1), "main", "ps_5_0", 2)

	d.Close()
	if n := d.failures.order.Len(); n != 0 || len(d.failures.entries) != 0 {
		t.Errorf("after Close the record holds %d entries, want none", n)
	}
}

// TestDevice3DFailureRecordTextBound verifies that the record keeps the first maxFailedCompileBytes of a
// longer error text. The first error keeps the whole text, and a later error has the start of it.
func TestDevice3DFailureRecordTextBound(t *testing.T) {
	d := newTestDevice3D(t)
	long := strings.Repeat("0123456789abcdef", maxFailedCompileBytes/16+64)
	d.compile = func(string, string, string) ([]byte, error) { return nil, errors.New(long) }
	log := recordCompiles(d)

	if err := failStage(t, d, "long"); err.Error() != long {
		t.Errorf("the first error has %d bytes, want the %d bytes of the compiler", len(err.Error()), len(long))
	}
	err := failStage(t, d, "long")
	if got := err.Error(); got != long[:maxFailedCompileBytes] {
		t.Errorf("the recorded error has %d bytes, want the first %d bytes of the text", len(got), maxFailedCompileBytes)
	}
	requireCompiles(t, log, "long", "main", "ps_5_0", 1)

	// The start of a string shares its memory, so a record of it would keep the whole text alive.
	text := d.failures.order.Front().Value.(*failedCompile).text
	if unsafe.StringData(text) == unsafe.StringData(long) {
		t.Error("the record shares the memory of the compiler text, want a copy of its start")
	}
}

// TestDevice3DFailureRecordUnavailable verifies that the device does not record an error that wraps
// gpu3d.ErrCompilerUnavailable. The next pipeline with that text compiles again and draws.
func TestDevice3DFailureRecordUnavailable(t *testing.T) {
	var calls []compileCall
	down := true
	compile := func(src, entry, target string) ([]byte, error) {
		if down {
			return nil, fmt.Errorf("start the test compiler: %w", gpu3d.ErrCompilerUnavailable)
		}
		return CompileStage(src, entry, target)
	}
	d := openResourceDevice(t, Device3DOptions{WARP: true, Compile: optionCompiles(&calls, compile)})

	for _, what := range []string{"the first pipeline while the compiler is down", "the second pipeline while the compiler is down"} {
		err := failPipeline(t, d, what, drawPipelineDesc(drawPixelHLSL))
		if !strings.Contains(err.Error(), "start the test compiler") {
			t.Errorf("%s: error %q, want the error of the option", what, err)
		}
		if !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			t.Errorf("%s: error %q does not wrap gpu3d.ErrCompilerUnavailable", what, err)
		}
	}
	down = false
	p := mustPipeline(t, d, drawPipelineDesc(drawPixelHLSL))
	drawTriangleWith(t, d, "the pipeline after the compiler is back", p, triangleWant(false))

	vertex := compileCall{src: drawVertexSource, entry: "main", target: "vs_5_0"}
	if n := len(slices.DeleteFunc(slices.Clone(calls), func(c compileCall) bool { return c != vertex })); n != 3 {
		t.Errorf("the vertex text compiled %d times, want 3: the device recorded a failure of the compiler", n)
	}
}

// TestDevice3DPipelineErrorKind verifies that a caller can tell a failure of the compiler from a text that
// is not valid. Each stage gives an error that wraps gpu3d.ErrCompilerUnavailable only for a failure of
// the compiler. Its text obeys the limit, and the error does not hold the longer text of the compiler.
func TestDevice3DPipelineErrorKind(t *testing.T) {
	long := strings.Repeat("x", 2*maxErrorBytes)
	for _, stage := range []string{"vs_5_0", "ps_5_0"} {
		for _, down := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s down %v", stage, down), func(t *testing.T) {
				d := openResourceDevice(t, Device3DOptions{WARP: true, Compile: func(src, entry, target string) ([]byte, error) {
					switch {
					case target != stage:
						return CompileStage(src, entry, target)
					case down:
						return nil, fmt.Errorf("%s: %w", long, gpu3d.ErrCompilerUnavailable)
					}
					return nil, errors.New(long)
				}})
				err := failPipeline(t, d, "the pipeline", drawPipelineDesc(drawPixelHLSL))
				if got := errors.Is(err, gpu3d.ErrCompilerUnavailable); got != down {
					t.Errorf("errors.Is(err, gpu3d.ErrCompilerUnavailable) = %v, want %v", got, down)
				}
				for e := err; e != nil; e = errors.Unwrap(e) {
					if n := len(e.Error()); n > maxErrorBytes {
						t.Errorf("an error of the chain has %d bytes, the limit is %d", n, maxErrorBytes)
					}
				}
			})
		}
	}
}

// swapPixelHLSL swaps two values, one with abs and one with a negation. The optimizer of D3DCompile
// makes one swap instruction of it, and the validator then refuses the modifiers. So each optimization
// level fails with an internal compiler error.
const swapPixelHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	bool left = i.pos.x < 32.0;
	float p = left ? abs(i.col.r) : -i.col.g;
	float q = left ? -i.col.g : abs(i.col.r);
	return float4(p, q, 0.0, 1.0);
}
`

// TestDevice3DCompilerInternalError draws with a valid text that the optimizer of D3DCompile cannot
// compile. The left half of the triangle has the red value in the red channel, and the right half has it
// in the green channel. The target stores a negative value as 0.
func TestDevice3DCompilerInternalError(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		p := mustPipeline(t, d, drawPipelineDesc(swapPixelHLSL))
		drawTriangleWith(t, d, "the pipeline of the swap", p, func(x, y int) [4]byte {
			return triangleWantWith(func(c [4]byte) [4]byte {
				if x < 32 {
					return [4]byte{c[0], 0, 0, 255}
				}
				return [4]byte{0, c[0], 0, 255}
			})(x, y)
		})
	})
}

// TestWithPlainCompile counts the calls of a compile function and reads their flags. Only an internal
// compiler error gives a second call, and the first error returns when both calls fail.
func TestWithPlainCompile(t *testing.T) {
	internal := errors.New("error X8000: D3D11 Internal Compiler Error: Invalid Bytecode")
	invalid := errors.New("error X3004: undeclared identifier")
	second := errors.New("the second compile failed")
	optimized, plain := shaderCompileFlags, uint32(_D3DCOMPILE_SKIP_OPTIMIZATION)
	cases := []struct {
		name    string
		results []error // the result of each call
		flags   []uint32
		want    error
	}{
		{"valid text", []error{nil}, []uint32{optimized}, nil},
		{"text that is not valid", []error{invalid}, []uint32{optimized}, invalid},
		{"internal error", []error{internal, nil}, []uint32{optimized, plain}, nil},
		{"two failures", []error{internal, second}, []uint32{optimized, plain}, internal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var flags []uint32
			code, err := withPlainCompile(func(f uint32) ([]byte, error) {
				flags = append(flags, f)
				if len(flags) > len(c.results) {
					return nil, errors.New("too many calls")
				}
				if err := c.results[len(flags)-1]; err != nil {
					return nil, err
				}
				return []byte{byte(len(flags))}, nil
			})
			if !slices.Equal(flags, c.flags) {
				t.Errorf("flags of the calls %#x, want %#x", flags, c.flags)
			}
			if err != c.want {
				t.Errorf("error %v, want %v", err, c.want)
			}
			if c.want == nil && !slices.Equal(code, []byte{byte(len(c.flags))}) {
				t.Errorf("code %v, want the code of call %d", code, len(c.flags))
			}
		})
	}
}

// TestCompileStageErrors verifies the error text of a text that is not valid HLSL. The text names the
// fault, and it does not name an internal compiler error. An empty text gives an error too.
func TestCompileStageErrors(t *testing.T) {
	_, err := CompileStage("float4 main() : SV_Target { return notDeclared; }", "main", "ps_5_0")
	if err == nil {
		t.Fatal("CompileStage compiled a text with an unknown name")
	}
	if text := err.Error(); !strings.Contains(text, "notDeclared") || strings.Contains(text, internalCompilerError) {
		t.Errorf("CompileStage: error %q, want the unknown name and no internal compiler error", text)
	}

	code, err := CompileStage("", "main", "ps_5_0")
	if err == nil {
		t.Fatalf("CompileStage of an empty text gave %d bytes, want an error", len(code))
	}
	if text := err.Error(); !strings.Contains(text, "empty") {
		t.Errorf("CompileStage of an empty text: error %q, want the reason", text)
	}
}
