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
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// compileCall is one compile of a stage on a device.
type compileCall struct {
	src, entry, target string
}

// compileLog records the compiles of the stages of one device.
type compileLog struct {
	calls []compileCall
}

// recordCompiles makes d record each compile of a stage in the returned log. Each compile still runs
// the compile function that d had before.
func recordCompiles(d *Device3D) *compileLog {
	log := &compileLog{}
	compile := d.compile
	d.compile = func(src, entry, target string) ([]byte, error) {
		log.calls = append(log.calls, compileCall{src: src, entry: entry, target: target})
		return compile(src, entry, target)
	}
	return log
}

// count returns the number of compiles of the text src with the entry point and the target.
func (l *compileLog) count(src, entry, target string) int {
	n := 0
	for _, c := range l.calls {
		if c == (compileCall{src: src, entry: entry, target: target}) {
			n++
		}
	}
	return n
}

// total returns the number of compiles.
func (l *compileLog) total() int {
	return len(l.calls)
}

// requireCompiles fails the test unless the log holds want compiles of src with the entry and the target.
func requireCompiles(t *testing.T, log *compileLog, src, entry, target string, want int) {
	t.Helper()

	if got := log.count(src, entry, target); got != want {
		t.Errorf("the %s text with the entry %q compiled %d times, want %d", target, entry, got, want)
	}
}

// triangleWantWith returns the image of the test triangle over the clear color. Each texel inside the
// triangle gets f of its color. The texels outside keep the clear color.
func triangleWantWith(f func(c [4]byte) [4]byte) func(x, y int) [4]byte {
	return func(x, y int) [4]byte {
		c := triangleWant(false)(x, y)
		if _, inside := triangleColor(x, y); !inside {
			return c
		}
		return f(c)
	}
}

var (
	// redMaskWant is the image through the write mask of the red channel. The green, blue, and alpha
	// channels keep the clear color.
	redMaskWant = triangleWantWith(func(c [4]byte) [4]byte {
		return [4]byte{c[0], clearTexel[1], clearTexel[2], clearTexel[3]}
	})
	// swappedWant is the image with the red and blue channels exchanged.
	swappedWant = triangleWantWith(func(c [4]byte) [4]byte { return [4]byte{c[2], c[1], c[0], c[3]} })
	// rggWant is the image with the blue channel replaced by the green channel.
	rggWant = triangleWantWith(func(c [4]byte) [4]byte { return [4]byte{c[0], c[1], c[1], c[3]} })
)

// drawTriangleWith draws the test triangle with p into a new target and compares each texel with want.
func drawTriangleWith(t *testing.T, d *Device3D, what string, p gpu3d.Pipeline, want func(x, y int) [4]byte) {
	t.Helper()

	target := newDrawTarget(t, d, gpu3d.FormatRGBA8)
	vb := newVertexBuffer(t, d, triangleVertices)
	mustDraw(t, d, baseCall(target, p, triangleBindings(vb), 3))
	requireImage(t, what, readAll(t, target), want, 2)
}

// TestDevice3DBytecodeReuse creates two pipelines from one shader pair with two blend states. Each stage
// compiles once, and each pipeline draws with its own blend state.
func TestDevice3DBytecodeReuse(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		log := recordCompiles(d)
		all := drawPipelineDesc(drawPixelHLSL)
		red := drawPipelineDesc(drawPixelHLSL)
		red.Blend = gpu3d.Blend{WriteMask: 1}
		pAll := mustPipeline(t, d, all)
		pRed := mustPipeline(t, d, red)

		requireCompiles(t, log, drawVertexSource, "main", "vs_5_0", 1)
		requireCompiles(t, log, drawPixelHLSL, "main", "ps_5_0", 1)
		if n := log.total(); n != 2 {
			t.Errorf("two pipelines of one shader pair compiled %d stages, want 2", n)
		}
		drawTriangleWith(t, d, "the pipeline that writes each channel", pAll, triangleWant(false))
		drawTriangleWith(t, d, "the pipeline that writes the red channel", pRed, redMaskWant)
	})
}

// twoEntryPixelHLSL holds two pixel entry points. The entry main returns the color, and the entry
// swapped returns the color with the red and blue channels exchanged.
const twoEntryPixelHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col, 1.0);
}

float4 swapped(PSIn i) : SV_Target {
	return float4(i.col.bgr, 1.0);
}
`

// rgbPixelHLSL returns the color through a swizzle. The test changes one byte of the swizzle.
const rgbPixelHLSL = `
struct PSIn {
	float4 pos : SV_Position;
	float3 col : TEXCOORD0;
};

float4 main(PSIn i) : SV_Target {
	return float4(i.col.rgb, 1.0);
}
`

// emptyStageHLSL compiles as a vertex shader and as a pixel shader with one entry point.
const emptyStageHLSL = "void main() {}\n"

// TestDevice3DBytecodeKey verifies that the target, the entry point, and each byte of the text select
// the bytecode. Each other key compiles again, and each pipeline draws its own pixels.
func TestDevice3DBytecodeKey(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		log := recordCompiles(d)

		// One text with two entry points compiles once for each entry point.
		mainDesc := drawPipelineDesc(twoEntryPixelHLSL)
		swappedDesc := drawPipelineDesc(twoEntryPixelHLSL)
		swappedDesc.FragmentEntry = "swapped"
		pMain := mustPipeline(t, d, mainDesc)
		pSwapped := mustPipeline(t, d, swappedDesc)
		requireCompiles(t, log, twoEntryPixelHLSL, "main", "ps_5_0", 1)
		requireCompiles(t, log, twoEntryPixelHLSL, "swapped", "ps_5_0", 1)
		drawTriangleWith(t, d, "the entry main", pMain, triangleWant(false))
		drawTriangleWith(t, d, "the entry swapped", pSwapped, swappedWant)

		// Two texts that differ in one byte compile once each.
		rggPixelHLSL := strings.Replace(rgbPixelHLSL, ".rgb,", ".rgg,", 1)
		if len(rggPixelHLSL) != len(rgbPixelHLSL) || rggPixelHLSL == rgbPixelHLSL {
			t.Fatal("the two pixel texts must have one length and differ")
		}
		pRGB := mustPipeline(t, d, drawPipelineDesc(rgbPixelHLSL))
		pRGG := mustPipeline(t, d, drawPipelineDesc(rggPixelHLSL))
		requireCompiles(t, log, rgbPixelHLSL, "main", "ps_5_0", 1)
		requireCompiles(t, log, rggPixelHLSL, "main", "ps_5_0", 1)
		drawTriangleWith(t, d, "the text with .rgb", pRGB, triangleWant(false))
		drawTriangleWith(t, d, "the text with .rgg", pRGG, rggWant)

		// One text with one entry point compiles once for each target. Direct3D refuses the bytecode
		// of a vertex shader for a pixel shader, so the pipeline needs the bytecode of each target.
		mustPipeline(t, d, gpu3d.PipelineDesc{
			VertexSource:   emptyStageHLSL,
			FragmentSource: emptyStageHLSL,
			VertexEntry:    "main",
			FragmentEntry:  "main",
			Blend:          gpu3d.Blend{WriteMask: 15},
		})
		requireCompiles(t, log, emptyStageHLSL, "main", "vs_5_0", 1)
		requireCompiles(t, log, emptyStageHLSL, "main", "ps_5_0", 1)
	})
}

// fakeStage returns the bytecode of a fake compile of the text src: size bytes that start with src.
func fakeStage(src string, size int) []byte {
	code := make([]byte, size)
	copy(code, src)
	return code
}

// stageOf returns the bytecode of src from the cache of d and fails the test unless it equals want.
func stageOf(t *testing.T, d *Device3D, src string, want []byte) {
	t.Helper()

	got, err := d.stageBytecode(src, "main", "ps_5_0")
	if err != nil {
		t.Fatalf("stageBytecode(%q): %v", src, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("stageBytecode(%q) gave %d bytes of another stage", src, len(got))
	}
}

// TestDevice3DBytecodeEntryBound fills the cache with maxBytecodeEntries texts and adds one more. The
// least recently used text then compiles again, and the text that was used last does not. A fake
// compile gives small bytecode, so the byte bound has no effect.
func TestDevice3DBytecodeEntryBound(t *testing.T) {
	d := newTestDevice3D(t)
	d.compile = func(src, _, _ string) ([]byte, error) { return fakeStage(src, 64), nil }
	log := recordCompiles(d)
	text := func(i int) string { return fmt.Sprintf("stage %d", i) }

	for i := range maxBytecodeEntries {
		stageOf(t, d, text(i), fakeStage(text(i), 64))
	}
	// A use of text 0 makes text 1 the least recently used text.
	stageOf(t, d, text(0), fakeStage(text(0), 64))
	if n := log.total(); n != maxBytecodeEntries {
		t.Fatalf("%d texts compiled %d times, want %d", maxBytecodeEntries, n, maxBytecodeEntries)
	}

	stageOf(t, d, text(maxBytecodeEntries), fakeStage(text(maxBytecodeEntries), 64))
	if n := log.count(text(maxBytecodeEntries), "main", "ps_5_0"); n != 1 {
		t.Fatalf("the text past the entry bound compiled %d times, want 1", n)
	}
	stageOf(t, d, text(0), fakeStage(text(0), 64))
	requireCompiles(t, log, text(0), "main", "ps_5_0", 1)
	stageOf(t, d, text(1), fakeStage(text(1), 64))
	requireCompiles(t, log, text(1), "main", "ps_5_0", 2)
}

// TestDevice3DBytecodeByteBound adds bytecode past maxBytecodeBytes with few entries. The least recently
// used text then compiles again, and the text that was used last does not. A bytecode larger than the
// bound is not kept, and it removes no other entry.
func TestDevice3DBytecodeByteBound(t *testing.T) {
	d := newTestDevice3D(t)
	// Three parts fit in the bound, and four parts do not.
	const part = maxBytecodeBytes / 3
	sizes := map[string]int{"a": part, "b": part, "c": part, "d": part, "huge": maxBytecodeBytes + 1}
	d.compile = func(src, _, _ string) ([]byte, error) { return fakeStage(src, sizes[src]), nil }
	log := recordCompiles(d)
	use := func(src string) { stageOf(t, d, src, fakeStage(src, sizes[src])) }

	// The second use of a makes b the least recently used text.
	for _, src := range []string{"a", "b", "c", "a"} {
		use(src)
	}
	if n := log.total(); n != 3 {
		t.Fatalf("three texts compiled %d times, want 3", n)
	}
	use("d")
	use("a")
	requireCompiles(t, log, "a", "main", "ps_5_0", 1)
	use("b")
	requireCompiles(t, log, "b", "main", "ps_5_0", 2)

	use("huge")
	use("huge")
	requireCompiles(t, log, "huge", "main", "ps_5_0", 2)
	use("b")
	requireCompiles(t, log, "b", "main", "ps_5_0", 2)
}

// TestDevice3DBytecodeReusedBuffer compiles each stage into one buffer, as a caller of a compiler process
// can do. The second stage overwrites the bytes of the first one. The pipeline still draws, and the
// cache still holds the bytecode of each stage.
func TestDevice3DBytecodeReusedBuffer(t *testing.T) {
	var buf []byte
	d := openResourceDevice(t, Device3DOptions{WARP: true, Compile: func(src, entry, target string) ([]byte, error) {
		code, err := CompileStage(src, entry, target)
		if err != nil {
			return nil, err
		}
		clear(buf)
		buf = append(buf[:0], code...)
		return buf, nil
	}})
	log := recordCompiles(d)
	desc := drawPipelineDesc(drawPixelHLSL)

	drawTriangleWith(t, d, "the first pipeline", mustPipeline(t, d, desc), triangleWant(false))
	drawTriangleWith(t, d, "the pipeline of the cache", mustPipeline(t, d, desc), triangleWant(false))
	if n := log.total(); n != 2 {
		t.Errorf("two pipelines of one shader pair compiled %d stages, want 2", n)
	}
}

// TestDevice3DBytecodeCopies verifies that the device keeps a copy of each bytecode. A change of the
// buffer of the compiler does not reach the bytecode that the device returned or cached, also when the
// bytecode is too long for the cache.
func TestDevice3DBytecodeCopies(t *testing.T) {
	d := newTestDevice3D(t)
	for name, size := range map[string]int{"cached": 64, "too long for the cache": maxBytecodeBytes + 1} {
		t.Run(name, func(t *testing.T) {
			var buf []byte
			d.compile = func(src, _, _ string) ([]byte, error) {
				buf = fakeStage(src, size)
				return buf, nil
			}
			got, err := d.stageBytecode(name, "main", "ps_5_0")
			if err != nil {
				t.Fatal(err)
			}
			clear(buf)
			if want := fakeStage(name, size); !bytes.Equal(got, want) {
				t.Error("the returned bytecode changed with the buffer of the compiler")
			}
			stageOf(t, d, name, fakeStage(name, size))
		})
	}
}

// TestDevice3DBytecodeOwnership verifies that each device keeps its own bytecode, and that Close of a
// device empties its cache. The other device keeps its bytecode.
func TestDevice3DBytecodeOwnership(t *testing.T) {
	first := openResourceDevice(t, Device3DOptions{WARP: true})
	second := openResourceDevice(t, Device3DOptions{WARP: true})
	firstLog, secondLog := recordCompiles(first), recordCompiles(second)
	desc := drawPipelineDesc(drawPixelHLSL)

	mustPipeline(t, first, desc)
	p, err := second.NewPipeline(desc)
	if err != nil {
		t.Fatalf("NewPipeline on the second device: %v", err)
	}
	p.Close()
	if firstLog.total() != 2 || secondLog.total() != 2 {
		t.Fatalf("the two devices compiled %d and %d stages, want 2 each", firstLog.total(), secondLog.total())
	}

	second.Close()
	if n, size := second.bytecode.order.Len(), second.bytecode.bytes; n != 0 || size != 0 {
		t.Errorf("after Close the cache holds %d entries of %d bytes, want none", n, size)
	}
	mustPipeline(t, first, desc)
	if n := firstLog.total(); n != 2 {
		t.Errorf("the first device compiled %d stages after the second device closed, want 2", n)
	}
}

// TestDevice3DBytecodeClearPair verifies that the depth clear takes its bytecode from the cache. The first
// depth texture compiles the two stages of the clear. After a release of the built-in shaders, the next
// clear compiles no stage and still writes its values.
func TestDevice3DBytecodeClearPair(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		log := recordCompiles(d)
		tex := newDepthTexture(t, d, 16, 8, gpu3d.UsageDepthStencil)
		requireCompiles(t, log, depthClearHLSL, "vsMain", "vs_5_0", 1)
		requireCompiles(t, log, depthClearHLSL, "psMain", "ps_5_0", 1)

		d.depthClear.release()
		c := gpu3d.DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0x5a}
		if err := tex.ClearDepthStencil(c); err != nil {
			t.Fatalf("ClearDepthStencil(%+v): %v", c, err)
		}
		if n := log.total(); n != 2 {
			t.Errorf("the clear pair compiled %d stages in all, want 2", n)
		}
		requireDepthBits(t, "the clear after the release of the shaders", tex, depthBits(0.25, 0x5a))
	})
}

// TestDevice3DBytecodeFailedCompile proves that the cache keeps no bytecode for a failed compile, and that
// the failure record keeps its error. Two pipelines with one broken fragment text compile that text once,
// and both errors hold the text of the compiler. The vertex text compiles once.
func TestDevice3DBytecodeFailedCompile(t *testing.T) {
	const broken = "float4 main() : SV_Target { return notDeclared; }"
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		log := recordCompiles(d)
		for i := range 2 {
			p, err := d.NewPipeline(drawPipelineDesc(broken))
			if err == nil {
				p.Close()
				t.Fatalf("pipeline %d of the broken text: no error", i)
			}
			if !strings.Contains(err.Error(), "D3DCompile failed") || !strings.Contains(err.Error(), "notDeclared") {
				t.Errorf("pipeline %d of the broken text: error %q, want the text of the compiler", i, err)
			}
		}
		requireCompiles(t, log, broken, "main", "ps_5_0", 1)
		requireCompiles(t, log, drawVertexSource, "main", "vs_5_0", 1)
		if n := d.bytecode.order.Len(); n != 1 {
			t.Errorf("the bytecode cache holds %d stages, want only the vertex stage", n)
		}
	})
}
