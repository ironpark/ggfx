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

//go:build linux && (amd64 || arm64)

package vulkan

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// deviceSide is the width and the height of most targets of the device tests, in texels.
const deviceSide = 16

// deviceIO declares the input and the output of the vertex shader of the device tests. The output is
// the input of each fragment shader.
const deviceIO = `
struct VSIn {
	@location(0) pos: vec2<f32>,
	@location(1) col: vec3<f32>,
}

struct VSOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) col: vec3<f32>,
}
`

// The WGSL texts of the device tests. A text has the bindings of the decoder: the vertex stage reads
// the descriptor set 0 and the fragment stage the set 1, with the constants at the binding 0, the
// texture of the slot u at 1+2u, and its sampler at 2+2u.
const (
	deviceVS = deviceIO + `
@vertex
fn vs_main(i: VSIn) -> VSOut {
	var o: VSOut;
	o.pos = vec4<f32>(i.pos, 0.0, 1.0);
	o.col = i.col;
	return o;
}
`
	// deviceColorFS writes the color of the vertices.
	deviceColorFS = deviceIO + `
@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return vec4<f32>(i.col, 1.0);
}
`
	// deviceTintFS writes the first vector of the fragment constants.
	deviceTintFS = deviceIO + `
struct FSConstants {
	tint: vec4<f32>,
}

@group(1) @binding(0) var<uniform> fc: FSConstants;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return fc.tint;
}
`
	// deviceSampleFS writes the texel at the center of the texture of the slot 0.
	deviceSampleFS = deviceIO + `
@group(1) @binding(1) var tex0: texture_2d<f32>;
@group(1) @binding(2) var samp0: sampler;

@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return textureSample(tex0, samp0, vec2<f32>(0.5, 0.5));
}
`
)

// deviceModule is a SPIR-V module of the device tests with the name of its entry point.
type deviceModule struct {
	code, entry string
}

// deviceModules holds the module of each WGSL text and stage that a test compiled.
var deviceModules sync.Map

// moduleOf returns the SPIR-V module of the entry point of one stage of a WGSL text.
func moduleOf(t *testing.T, text string, stage ir.ShaderStage, entry string) deviceModule {
	t.Helper()
	key := fmt.Sprintf("%d %s %s", stage, entry, text)
	if m, ok := deviceModules.Load(key); ok {
		return m.(deviceModule)
	}
	words, name := compileWGSL(t, text, stage, entry)
	code := make([]byte, 0, 4*len(words))
	for _, w := range words {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	m := deviceModule{code: string(code), entry: name}
	deviceModules.Store(key, m)
	return m
}

// deviceFixture is one open device for a test.
type deviceFixture struct {
	t *testing.T
	d *DeviceVulkan
}

// newDeviceFixture opens a device that the cleanup of the test closes, see newTestDevice.
func newDeviceFixture(t *testing.T) *deviceFixture {
	t.Helper()
	return &deviceFixture{t: t, d: newTestDevice(t)}
}

// The colors of the device tests as floats and as RGBA8 texels.
var (
	deviceBase      = [4]float32{0.2, 0.4, 0.6, 0.8}
	deviceBaseTexel = [4]byte{51, 102, 153, 204}
	deviceGreen     = [4]byte{0, 255, 0, 255}
	deviceRed       = [4]byte{255, 0, 0, 255}
	deviceWhite     = [4]byte{255, 255, 255, 255}
)

// desc returns the descriptor of a pipeline with deviceVS and the fragment text fs for an RGBA8
// target. One vertex buffer holds the position at byte 0 and the color at byte 8 of each vertex.
func (f *deviceFixture) desc(fs string) gpu3d.PipelineDesc {
	f.t.Helper()
	v := moduleOf(f.t, deviceVS, ir.StageVertex, "vs_main")
	p := moduleOf(f.t, fs, ir.StageFragment, "fs_main")
	return gpu3d.PipelineDesc{
		VertexSource:   v.code,
		FragmentSource: p.code,
		VertexEntry:    v.entry,
		FragmentEntry:  p.entry,
		Attributes: []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Offset: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 0, Offset: 8, Format: gpu3d.FormatRGB32F},
		},
		Blend:        gpu3d.Blend{WriteMask: 15},
		TargetFormat: gpu3d.FormatRGBA8,
	}
}

// pipeline creates a pipeline and closes it at the end of the test.
func (f *deviceFixture) pipeline(desc gpu3d.PipelineDesc) *pipelineVulkan {
	f.t.Helper()
	p, err := f.d.NewPipeline(desc)
	if err != nil {
		f.t.Fatalf("NewPipeline: %v", err)
	}
	f.t.Cleanup(p.Close)
	return p.(*pipelineVulkan)
}

// deviceVertexStride is the size of one vertex of quadBytes, in bytes.
const deviceVertexStride = 20

// quadBytes returns the six vertices of a quad that covers clip space, each with the color rgb.
func quadBytes(rgb [3]float32) []byte {
	var out []byte
	for _, p := range [][2]float32{{-1, -1}, {1, -1}, {-1, 1}, {-1, 1}, {1, -1}, {1, 1}} {
		out = append(out, floatBytes(p[0], p[1], rgb[0], rgb[1], rgb[2])...)
	}
	return out
}

// buffer creates a buffer with the bytes data and closes it at the end of the test.
func (f *deviceFixture) buffer(data []byte, usage gpu3d.Usage) *bufferVulkan {
	f.t.Helper()
	b, err := f.d.NewBuffer(gpu3d.BufferDesc{Size: len(data), Usage: usage})
	if err != nil {
		f.t.Fatalf("NewBuffer: %v", err)
	}
	f.t.Cleanup(b.Close)
	if err := b.Update(0, data); err != nil {
		f.t.Fatalf("Buffer.Update: %v", err)
	}
	return b.(*bufferVulkan)
}

// quad creates a vertex buffer with quadBytes of the color rgb.
func (f *deviceFixture) quad(rgb [3]float32) *bufferVulkan {
	f.t.Helper()
	return f.buffer(quadBytes(rgb), gpu3d.UsageVertex)
}

// texture creates a texture and closes it at the end of the test.
func (f *deviceFixture) texture(w, h int, format gpu3d.Format, usage gpu3d.Usage) *textureVulkan {
	f.t.Helper()
	tex, err := f.d.NewTexture(gpu3d.TextureDesc{Width: w, Height: h, Format: format, Usage: usage})
	if err != nil {
		f.t.Fatalf("NewTexture: %v", err)
	}
	f.t.Cleanup(tex.Close)
	return tex.(*textureVulkan)
}

// target creates an RGBA8 render target of deviceSide texels that a shader can read, cleared to
// deviceBase.
func (f *deviceFixture) target() *textureVulkan {
	f.t.Helper()
	tex := f.texture(deviceSide, deviceSide, gpu3d.FormatRGBA8, gpu3d.UsageRenderTarget|gpu3d.UsageSampled)
	f.must(tex.Clear(deviceBase))
	return tex
}

// must fails the test for an error.
func (f *deviceFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// call returns a draw of the six vertices of vb into the whole target.
func (f *deviceFixture) call(target *textureVulkan, p *pipelineVulkan, vb *bufferVulkan) gpu3d.DrawCall {
	return gpu3d.DrawCall{
		Target:        target,
		Pipeline:      p,
		VertexBuffers: []gpu3d.VertexBuffer{{Buffer: vb, Stride: deviceVertexStride}},
		Viewport:      gpu3d.Viewport{W: float32(target.desc.Width), H: float32(target.desc.Height), MaxZ: 1},
		Scissor:       target.bounds(),
		Count:         6,
	}
}

// read returns the RGBA8 texels of tex without padding.
func (f *deviceFixture) read(tex *textureVulkan) []byte {
	f.t.Helper()
	got, err := tex.Read(tex.bounds(), 4*tex.desc.Width)
	if err != nil {
		f.t.Fatalf("Texture.Read: %v", err)
	}
	return got
}

// requireTexels fails the test unless the texel (x, y) of tex is want(x, y), for each texel.
func (f *deviceFixture) requireTexels(what string, tex *textureVulkan, want func(x, y int) [4]byte) {
	f.t.Helper()
	got := f.read(tex)
	for y := range tex.desc.Height {
		for x := range tex.desc.Width {
			if texel := [4]byte(got[4*(y*tex.desc.Width+x):]); texel != want(x, y) {
				f.t.Fatalf("%s: texel (%d, %d) is %v, want %v", what, x, y, texel, want(x, y))
			}
		}
	}
}

// requireColor fails the test unless each texel of tex is want.
func (f *deviceFixture) requireColor(what string, tex *textureVulkan, want [4]byte) {
	f.t.Helper()
	f.requireTexels(what, tex, func(int, int) [4]byte { return want })
}

// requireIdle fails the test unless the device holds nothing for a command buffer: the GPU ran each
// one, and the device destroyed each retired object.
func (f *deviceFixture) requireIdle(what string) {
	f.t.Helper()
	d := f.d
	f.must(d.finish())
	if d.cb != 0 || len(d.inflight) != 0 || len(d.retired) != 0 || d.pendingBytes != 0 || d.inflightBytes != 0 || d.retiredSamplers != 0 {
		f.t.Errorf("%s: command buffer %#x, %d in flight, %d retired objects, %d pending bytes, %d bytes in flight, %d retired samplers; want none",
			what, d.cb, len(d.inflight), len(d.retired), d.pendingBytes, d.inflightBytes, d.retiredSamplers)
	}
	for i := range d.slots {
		if s := &d.slots[i]; s.busy || len(s.sets) != 0 || len(s.pools) > maxIdlePools {
			f.t.Errorf("%s: slot %d is busy: %t, with %d sets and %d pools", what, i, s.busy, len(s.sets), len(s.pools))
		}
	}
}

// TestMemBlockFreeList checks the free ranges of one memory block: the alignment of a range, the
// parts that it leaves before and after it, and the join of the ranges that come back.
func TestMemBlockFreeList(t *testing.T) {
	b := &memBlock{size: 1024, free: []memSpan{{size: 1024}}}
	take := func(size, align vkDeviceSize) allocation {
		t.Helper()
		al, ok := b.take(size, align)
		if !ok {
			t.Fatalf("take(%d, %d): no room in %v", size, align, b.free)
		}
		if al.off%align != 0 || al.size != size {
			t.Fatalf("take(%d, %d) = offset %d, size %d", size, align, al.off, al.size)
		}
		return al
	}
	a := take(100, 1)
	c := take(64, 64) // leaves the bytes 100 to 127 free before it
	e := take(200, 256)
	if want := []memSpan{{100, 28}, {192, 64}, {456, 568}}; !equalSpans(b.free, want) {
		t.Fatalf("free ranges are %v, want %v", b.free, want)
	}
	if _, ok := b.take(569, 1); ok {
		t.Error("take found 569 free bytes in a row")
	}
	if b.live != 3 {
		t.Errorf("live = %d, want 3", b.live)
	}
	b.give(c) // joins the ranges on both sides
	if want := []memSpan{{100, 156}, {456, 568}}; !equalSpans(b.free, want) {
		t.Fatalf("free ranges after the middle one are %v, want %v", b.free, want)
	}
	b.give(a) // joins the range after it
	b.give(e) // joins both
	if want := []memSpan{{0, 1024}}; !equalSpans(b.free, want) || b.live != 0 {
		t.Fatalf("free ranges at the end are %v with %d live, want %v with 0", b.free, b.live, want)
	}
	// A range that touches no free range stands alone.
	x, y, z := take(10, 1), take(10, 1), take(10, 1)
	b.give(y)
	if want := []memSpan{{10, 10}, {30, 994}}; !equalSpans(b.free, want) {
		t.Fatalf("free ranges are %v, want %v", b.free, want)
	}
	b.give(x)
	b.give(z)
	if want := []memSpan{{0, 1024}}; !equalSpans(b.free, want) {
		t.Fatalf("free ranges at the end are %v, want %v", b.free, want)
	}
}

// equalSpans reports whether two lists of free ranges are equal.
func equalSpans(a, b []memSpan) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAllocatorPools checks the memory pools of a device: buffers and images have blocks of their
// own, a large resource has a block of its own, a pool gives a block without a resource back, and the
// allocator keeps the limit of the driver on the number of allocations.
func TestAllocatorPools(t *testing.T) {
	f := newDeviceFixture(t)
	d, a := f.d, f.d.mem
	for key, blocks := range a.pools {
		for _, b := range blocks {
			if b.kind != key.kind || b.typ != key.typ || b.dedicated || (b.kind == memImages) != (b.mapped == nil) {
				t.Errorf("pool %+v holds a block of the kind %d, type %d, dedicated %t, mapped %t", key, b.kind, b.typ, b.dedicated, b.mapped != nil)
			}
		}
	}
	kinds := map[memKind]bool{}
	for key := range a.pools {
		kinds[key.kind] = true
	}
	if !kinds[memBuffers] || !kinds[memImages] {
		t.Fatalf("the pools of a new device are %v, want one of buffers and one of images", a.pools)
	}
	base := a.count

	// Buffers of 3 MiB each fill the first block of 4 MiB, so the pool grows, and it shrinks again.
	var buffers []gpu3d.Buffer
	for range 6 {
		b, err := d.NewBuffer(gpu3d.BufferDesc{Size: 3 << 20, Usage: gpu3d.UsageVertex})
		if err != nil {
			t.Fatal(err)
		}
		buffers = append(buffers, b)
	}
	grown := a.count
	if grown <= base {
		t.Errorf("%d blocks after 18 MiB of buffers, %d before", grown, base)
	}
	for _, b := range buffers {
		vk := b.(*bufferVulkan)
		if vk.al.block.dedicated || vk.al.block.kind != memBuffers || vk.al.block.mapped == nil {
			t.Errorf("a buffer of 3 MiB has a block with dedicated %t, kind %d", vk.al.block.dedicated, vk.al.block.kind)
		}
		b.Close()
	}
	if a.count > base+1 {
		t.Errorf("%d blocks after the close of the buffers, want at most %d", a.count, base+1)
	}

	// A buffer above the largest block has a block of its own, which goes with the buffer.
	count := a.count
	big, err := d.NewBuffer(gpu3d.BufferDesc{Size: memMaxChunkBytes + 4096, Usage: gpu3d.UsageVertex})
	if err != nil {
		t.Fatal(err)
	}
	if block := big.(*bufferVulkan).al.block; !block.dedicated || a.count != count+1 {
		t.Errorf("a buffer above %d bytes has a block with dedicated %t, and the device has %d blocks, %d before", memMaxChunkBytes, block.dedicated, a.count, count)
	}
	big.Close()
	if a.count != count {
		t.Errorf("%d blocks after the close of the large buffer, want %d", a.count, count)
	}

	// The limit of the driver on the number of allocations is an error, not a call of Vulkan.
	limit := a.limit
	a.limit = a.count
	if _, err := d.NewBuffer(gpu3d.BufferDesc{Size: memMaxChunkBytes + 4096, Usage: gpu3d.UsageVertex}); err == nil || !strings.Contains(err.Error(), "limit of the driver") {
		t.Errorf("NewBuffer at the limit of allocations: %v, want an error of the limit", err)
	}
	a.limit = limit
	f.requireIdle("at the end")
}

// TestDeferredDestroy checks the queue of retired objects: a resource that a command buffer uses lives
// until the GPU ran that command buffer, its bytes count for that command buffer, and a resource that
// no command buffer uses goes at once.
func TestDeferredDestroy(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceColorFS))
	vb := f.quad([3]float32{0, 1, 0})
	keep := f.target()

	// No command buffer uses a new texture.
	unused := f.texture(deviceSide, deviceSide, gpu3d.FormatRGBA8, gpu3d.UsageRenderTarget)
	unused.Close()
	if len(d.retired) != 0 || d.pendingBytes != 0 {
		t.Fatalf("%d retired objects and %d pending bytes after the close of an unused texture", len(d.retired), d.pendingBytes)
	}

	// The current command buffer uses the target of a draw.
	current := f.target()
	f.must(d.Draw(f.call(current, p, vb)))
	if d.cb == 0 || current.used != d.serial {
		t.Fatalf("the draw left the command buffer %#x and the use %d of its target, serial %d", d.cb, current.used, d.serial)
	}
	cost := d.TextureMemoryBytes(current.desc)
	current.Close()
	if len(d.retired) != 1 || d.pendingBytes != cost {
		t.Fatalf("%d retired objects and %d pending bytes after the close of the target, want 1 and %d", len(d.retired), d.pendingBytes, cost)
	}

	// A command buffer in flight uses the target of a draw before the submit.
	flying := f.target()
	f.must(d.Draw(f.call(flying, p, vb)))
	f.must(d.Draw(f.call(keep, p, vb)))
	d.flush()
	if d.pendingBytes != 0 || d.inflightBytes != cost || len(d.inflight) != 1 || len(d.retired) != 1 {
		t.Fatalf("after the submit: %d pending bytes, %d bytes in flight, %d in flight, %d retired", d.pendingBytes, d.inflightBytes, len(d.inflight), len(d.retired))
	}
	flying.Close()
	if d.inflightBytes != 2*cost || d.inflight[0].bytes != 2*cost || len(d.retired) != 2 || d.pendingBytes != 0 {
		t.Fatalf("after the close of a target in flight: %d bytes in flight, %d of the slot, %d retired, %d pending bytes",
			d.inflightBytes, d.inflight[0].bytes, len(d.retired), d.pendingBytes)
	}

	// The fence of the command buffer frees both.
	f.requireIdle("after the wait")
	f.requireColor("the target that stays", keep, deviceGreen)

	// A replaced buffer and a closed buffer follow the same rules.
	f.must(d.Draw(f.call(keep, p, vb)))
	old := vb.buffer
	f.must(vb.Update(0, quadBytes([3]float32{1, 0, 0})))
	if vb.buffer == old || len(d.retired) != 1 || d.pendingBytes != vb.cost() {
		t.Fatalf("an update of a buffer in use kept the buffer: %t, with %d retired objects and %d pending bytes", vb.buffer == old, len(d.retired), d.pendingBytes)
	}
	f.must(d.Draw(f.call(keep, p, vb)))
	vb.Close()
	if len(d.retired) != 2 || d.pendingBytes != 2*vb.cost() {
		t.Fatalf("%d retired objects and %d pending bytes after the close of the buffer", len(d.retired), d.pendingBytes)
	}
	f.requireColor("the draw with the new bytes", keep, deviceRed)
	f.requireIdle("at the end")
}

// TestImageStateTransition checks the barrier tracker without a device: when a use needs a barrier,
// and the stages and the access types that the barrier waits for.
func TestImageStateTransition(t *testing.T) {
	var s imageState
	var b vkImageMemoryBarrier2
	step := func(what string, u imageUse, want bool, srcStage, srcAccess uint64, oldLayout uint32) {
		t.Helper()
		b = vkImageMemoryBarrier2{}
		if got := s.transition(u, &b); got != want {
			t.Fatalf("%s: barrier %t, want %t", what, got, want)
		}
		if !want {
			return
		}
		if b.srcStageMask != srcStage || b.srcAccessMask != srcAccess || b.oldLayout != oldLayout ||
			b.dstStageMask != u.stage || b.dstAccessMask != u.access || b.newLayout != u.layout {
			t.Fatalf("%s: barrier from stage %#x access %#x layout %d to stage %#x access %#x layout %d, want from stage %#x access %#x layout %d",
				what, b.srcStageMask, b.srcAccessMask, b.oldLayout, b.dstStageMask, b.dstAccessMask, b.newLayout, srcStage, srcAccess, oldLayout)
		}
		if b.srcQueueFamilyIndex != vkQueueFamilyIgnored || b.dstQueueFamilyIndex != vkQueueFamilyIgnored {
			t.Fatalf("%s: the barrier names a queue family", what)
		}
	}
	color, sampled, src, dst := useColorTarget, useSampled, useTransferSrc, useTransferDst
	step("first use", color, true, vkPipelineStage2None, vkAccess2None, vkImageLayoutUndefined)
	// A second rendering loads what the first one stored.
	step("write after a write in one layout", color, true, color.stage, color.access, color.layout)
	step("sample after a write", sampled, true, color.stage, color.access, color.layout)
	step("sample again", sampled, false, 0, 0, 0)
	step("copy from after a sample", src, true, color.stage|sampled.stage, color.access|sampled.access, sampled.layout)
	step("copy from again", src, false, 0, 0, 0)
	// A write waits for the last write and for each read after it.
	step("write after the reads", color, true, color.stage|src.stage, color.access|src.access, src.layout)
	step("copy into after a write", dst, true, color.stage, color.access, color.layout)
	step("copy into again", dst, true, dst.stage, dst.access, dst.layout)
	step("sample after a copy", sampled, true, dst.stage, dst.access, dst.layout)
	step("write after a sample", color, true, dst.stage|sampled.stage, dst.access|sampled.access, sampled.layout)

	var depth imageState
	s = depth
	step("first use of a depth texture", useDepthTarget, true, vkPipelineStage2None, vkAccess2None, vkImageLayoutUndefined)
	step("depth test after a depth write", useDepthTarget, true, useDepthTarget.stage, useDepthTarget.access, useDepthTarget.layout)
	step("sample of a depth texture", sampled, true, useDepthTarget.stage, useDepthTarget.access, useDepthTarget.layout)
}

// TestBarrierSync runs each order of the uses of a texture on a device with the synchronization
// validation: a draw into a texture, a read of it by a shader, a copy from it and into it, an update,
// and a read by the host. The cleanup of the test fails for each error of the layer.
func TestBarrierSync(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	color := f.pipeline(f.desc(deviceColorFS))
	sample := f.pipeline(f.desc(deviceSampleFS))
	green, red := f.quad([3]float32{0, 1, 0}), f.quad([3]float32{1, 0, 0})
	a, b := f.target(), f.target()
	nearest := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}
	sampleInto := func(dst, src *textureVulkan) {
		t.Helper()
		c := f.call(dst, sample, green)
		c.FSTextures = []gpu3d.TextureBinding{{Texture: src, Sampler: nearest}}
		f.must(d.Draw(c))
	}

	// Write, then two renderings of one target, which a clear splits.
	f.must(d.Draw(f.call(a, color, green)))
	f.must(d.Draw(f.call(b, color, red)))
	f.must(d.Draw(f.call(a, color, green)))
	// Sample after a write, and write after a sample, in one command buffer.
	sampleInto(b, a)
	f.must(d.Draw(f.call(a, color, red)))
	sampleInto(b, a)
	f.requireColor("b reads a after the second draw", b, deviceRed)
	// The same over the end of a command buffer.
	f.must(d.Draw(f.call(a, color, green)))
	d.flush()
	sampleInto(b, a)
	d.flush()
	f.must(d.Draw(f.call(a, color, red)))
	f.requireColor("b reads a over a submit", b, deviceGreen)
	f.requireColor("a after its last draw", a, deviceRed)

	// A copy reads a and writes b, and the next copy goes the other way.
	whole := gpu3d.TextureCopy{Src: a, Dst: b, SrcRect: a.bounds()}
	f.must(d.CopyTexture(whole))
	f.must(d.Draw(f.call(a, color, green)))
	back := gpu3d.TextureCopy{Src: b, Dst: a, SrcRect: image.Rect(0, 0, deviceSide/2, deviceSide), DstOrigin: image.Pt(deviceSide/2, 0)}
	f.must(d.CopyTexture(back))
	f.must(d.CopyTexture(back)) // two copies into one layout
	flip := gpu3d.TextureCopy{Src: a, Dst: b, SrcRect: a.bounds(), FlipY: true}
	f.must(d.CopyTexture(flip))
	halves := func(x, _ int) [4]byte {
		if x < deviceSide/2 {
			return deviceGreen
		}
		return deviceRed
	}
	f.requireTexels("a after the copies", a, halves)
	f.requireTexels("b after the flip", b, halves)

	// An update after a draw, a draw after an update, and a read between two updates.
	pixels := bytes.Repeat(deviceWhite[:], deviceSide*deviceSide)
	f.must(a.Update(a.bounds(), pixels, 4*deviceSide))
	sampleInto(b, a)
	f.must(a.Update(image.Rect(0, 0, 4, 4), bytes.Repeat(deviceRed[:], 16), 16))
	f.requireColor("b reads the update", b, deviceWhite)
	f.must(a.Update(image.Rect(4, 4, 8, 8), bytes.Repeat(deviceGreen[:], 16), 16))
	f.requireTexels("a after the updates", a, func(x, y int) [4]byte {
		switch {
		case x < 4 && y < 4:
			return deviceRed
		case x >= 4 && x < 8 && y >= 4 && y < 8:
			return deviceGreen
		}
		return deviceWhite
	})

	// A depth texture: a target, then a texture of a shader, then a target again.
	depthDesc := f.desc(deviceColorFS)
	depthDesc.HasDepth = true
	withDepth := f.pipeline(depthDesc)
	depth := f.texture(deviceSide, deviceSide, gpu3d.FormatD24S8, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
	f.must(depth.ClearDepthStencil(gpu3d.DepthStencilClear{Depth: true, Z: 0.5}))
	drawDepth := func() {
		t.Helper()
		c := f.call(a, withDepth, green)
		c.DepthTarget = depth
		c.DepthStencil = gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareAlways}
		f.must(d.Draw(c))
	}
	drawDepth()
	sampleInto(b, depth)
	drawDepth()
	sampleInto(b, depth)
	// The quad has the depth 0, and a shader reads a depth texture as (D, 0, 0, 1).
	f.requireColor("b reads the depth", b, [4]byte{0, 0, 0, 255})
	f.requireIdle("at the end")
	assertNoValidationErrors(t, d.inst)
}

// TestResourceChurn creates, uses, and closes 1,000 sets of resources on one device. The device must
// hold nothing of them at the end: no memory block above the ones that it keeps, no retired object, and
// no object that the validation layer finds at the close of the device.
func TestResourceChurn(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceSampleFS))
	depthDesc := f.desc(deviceColorFS)
	depthDesc.HasDepth = true
	withDepth := f.pipeline(depthDesc)
	keep := f.target()
	nearest := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}
	texel := []byte{255, 0, 0, 255}
	var blocks, mostBlocks int
	for i := range 1000 {
		vb, err := d.NewBuffer(gpu3d.BufferDesc{Size: 6 * deviceVertexStride, Usage: gpu3d.UsageVertex})
		f.must(err)
		f.must(vb.Update(0, quadBytes([3]float32{0, 1, 0})))
		tex, err := d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		f.must(err)
		f.must(tex.Update(image.Rect(1, 1, 2, 2), texel, 4))
		target, err := d.NewTexture(gpu3d.TextureDesc{Width: deviceSide, Height: deviceSide, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
		f.must(err)
		depth, err := d.NewTexture(gpu3d.TextureDesc{Width: deviceSide, Height: deviceSide, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil})
		f.must(err)

		c := f.call(target.(*textureVulkan), withDepth, vb.(*bufferVulkan))
		c.DepthTarget = depth
		c.DepthStencil = gpu3d.DepthStencil{DepthTest: true, DepthWrite: true, DepthFunc: gpu3d.CompareLEqual}
		f.must(d.Draw(c))
		c = f.call(keep, p, vb.(*bufferVulkan))
		c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: nearest}}
		f.must(d.Draw(c))
		f.must(d.CopyTexture(gpu3d.TextureCopy{Src: target, Dst: keep, SrcRect: image.Rect(0, 0, 2, 2)}))
		if i%100 == 0 {
			one, err := d.NewPipeline(f.desc(deviceTintFS))
			f.must(err)
			c := f.call(keep, one.(*pipelineVulkan), vb.(*bufferVulkan))
			c.FSConstants = floatBytes(1, 1, 1, 1)
			f.must(d.Draw(c))
			one.Close()
		}
		for _, r := range []interface{ Close() }{vb, tex, target, depth} {
			r.Close()
		}
		if i == 99 {
			f.must(d.finish())
			blocks = d.mem.count
		}
		mostBlocks = max(mostBlocks, d.mem.count)
		if len(d.inflight) > maxInflight || d.inflightBytes+d.pendingBytes > 2*maxTotalPendingBytes {
			t.Fatalf("iteration %d: %d command buffers in flight with %d bytes, and %d pending bytes", i, len(d.inflight), d.inflightBytes, d.pendingBytes)
		}
	}
	f.requireIdle("after 1,000 iterations")
	if d.mem.count > blocks {
		t.Errorf("%d memory blocks after 1,000 iterations, %d after 100", d.mem.count, blocks)
	}
	if len(d.buffers) != 0 || len(d.textures) != 1 || len(d.pipelines) != 2 {
		t.Errorf("the device holds %d buffers, %d textures, and %d pipelines, want 0, 1, and 2", len(d.buffers), len(d.textures), len(d.pipelines))
	}
	t.Logf("%d memory blocks at the end, at most %d, %d command buffers", d.mem.count, mostBlocks, d.serial-1)
}

// TestConstantRing draws 8192 times with other constants each time, one texel for each draw, and reads
// each texel. No draw may read the constants of another one, also over the end of a command buffer and
// of a chunk, and the ring must not grow without a bound.
func TestConstantRing(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	const w, h = 128, 64
	desc := f.desc(deviceTintFS)
	desc.Scissor = true
	p := f.pipeline(desc)
	if p.vsConstants != 0 || p.fsConstants != 16 {
		t.Fatalf("the pipeline reads %d and %d bytes of constants, want 0 and 16", p.vsConstants, p.fsConstants)
	}
	vb := f.quad([3]float32{})
	target := f.texture(w, h, gpu3d.FormatRGBA8, gpu3d.UsageRenderTarget)
	texel := func(i int) [4]byte { return [4]byte{byte(i), byte(i >> 8), byte(i * 7), 255} }
	c := f.call(target, p, vb)
	chunks := map[uint64]bool{}
	for i := range w * h {
		want := texel(i)
		c.FSConstants = floatBytes(float32(want[0])/255, float32(want[1])/255, float32(want[2])/255, 1)
		c.Scissor = image.Rect(i%w, i/w, i%w+1, i/w+1)
		f.must(d.Draw(c))
		if d.ring.cur != nil {
			chunks[d.ring.cur.id] = true
		}
		if n := len(d.ring.full) + len(d.ring.free); n > 8 {
			t.Fatalf("draw %d: the ring has %d chunks that wait", i, n)
		}
	}
	if d.serial < 8 {
		t.Errorf("%d command buffers for 8192 draws, want at least 8", d.serial)
	}
	f.requireTexels("8192 draws", target, func(x, y int) [4]byte { return texel(y*w + x) })
	if len(d.ring.full) != 0 || len(d.ring.free) > maxFreeChunks {
		t.Errorf("the ring has %d full and %d free chunks after the wait", len(d.ring.full), len(d.ring.free))
	}
	t.Logf("%d chunks, %d command buffers", len(chunks), d.serial-1)

	// A draw with the constants of the draw before takes no new block.
	f.must(d.Draw(c))
	pending, off := d.pendingBytes, d.ring.cur.off
	f.must(d.Draw(c))
	if d.pendingBytes != pending || d.ring.cur.off != off {
		t.Errorf("a draw with the same constants took %d bytes of the ring", d.ring.cur.off-off)
	}
	// A block starts at a multiple of the alignment, and the range of its descriptor ends in the chunk.
	if d.ring.align < ringMinAlign || off%d.ring.align != 0 || off+maxConstantBytes > ringChunkBytes {
		t.Errorf("the ring has the alignment %d and the offset %d", d.ring.align, off)
	}
	f.requireIdle("at the end")
}

// TestConstantRingTail fills chunks with blocks of the largest size. The range of each descriptor
// ends inside its chunk, which the validation layer checks, and a shorter block after them reads zeros
// behind its constants.
func TestConstantRingTail(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	r := &d.ring
	ones := bytes.Repeat([]byte{0xff}, maxConstantBytes)
	for i := range 40 {
		b, n, err := r.block(1, ones[:maxConstantBytes-16*(i%2)], maxConstantBytes, 1)
		f.must(err)
		if n != maxConstantBytes || b.off+maxConstantBytes > len(b.chunk.mem) || b.off > ringChunkBytes-2*maxConstantBytes {
			t.Fatalf("block %d: %d new bytes at the offset %d of a chunk of %d bytes", i, n, b.off, len(b.chunk.mem))
		}
	}
	if len(r.full) != 2 {
		t.Errorf("%d full chunks after 40 blocks of 64 KiB, want 2", len(r.full))
	}
	// The chunks come back when the command buffer 1 completed, and a block in one of them has zeros
	// after its constants.
	r.reclaim(1)
	if len(r.full) != 0 || len(r.free) != 2 || r.cur.off != 0 {
		t.Fatalf("after the reclaim: %d full, %d free, offset %d", len(r.full), len(r.free), r.cur.off)
	}
	b, _, err := r.block(0, []byte{1, 2, 3, 4}, 4096, 2)
	f.must(err)
	if got := b.chunk.mem[b.off : b.off+4096]; !bytes.Equal(got[:4], []byte{1, 2, 3, 4}) || !bytes.Equal(got[4:], make([]byte, 4092)) {
		t.Error("a block in a used chunk does not have zeros after its constants")
	}
	// More free chunks than the ring keeps go back to the device.
	for i := range 8 * 17 {
		_, n, err := r.block(1, ones[:maxConstantBytes-16*(i%2)], maxConstantBytes, 3)
		f.must(err)
		if n != maxConstantBytes {
			t.Fatalf("block %d took %d new bytes", i, n)
		}
	}
	if len(r.full) != 8 || len(r.free) != 0 {
		t.Fatalf("%d full and %d free chunks after 136 blocks of 64 KiB, want 8 and 0", len(r.full), len(r.free))
	}
	r.reclaim(3)
	if len(r.full) != 0 || len(r.free) != maxFreeChunks {
		t.Errorf("after the second reclaim: %d full, %d free, want 0 and %d", len(r.full), len(r.free), maxFreeChunks)
	}
}

// TestConsecutiveCopies records more copies than one command buffer takes. The device submits at the
// limit, keeps at most maxInflight command buffers in flight, and the last copy is in the result.
func TestConsecutiveCopies(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	src := f.texture(8, 8, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
	dst := f.texture(8, 8, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
	pixels := make([]byte, 4*8*8)
	for i := range pixels {
		pixels[i] = byte(i*13 + 5)
	}
	f.must(src.Update(src.bounds(), pixels, 32))
	first := d.serial
	for i := range 2*maxCommandBlits + 100 {
		x := i % 8
		f.must(d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(x, 0, x+1, 8), DstOrigin: image.Pt(x, 0)}))
		if d.blits >= maxCommandBlits || len(d.inflight) > maxInflight {
			t.Fatalf("copy %d: %d copy commands in the command buffer, %d command buffers in flight", i, d.blits, len(d.inflight))
		}
	}
	if d.serial-first < 2 {
		t.Errorf("%d submits for %d copies, want at least 2", d.serial-first, 2*maxCommandBlits+100)
	}
	if got := f.read(dst); !bytes.Equal(got, pixels) {
		t.Error("the destination does not hold the texels of the source")
	}
	// The same for updates, each of which is one copy from a staging buffer.
	first = d.serial
	for i := range maxCommandBlits + 10 {
		f.must(dst.Update(image.Rect(i%8, i%8, i%8+1, i%8+1), []byte{byte(i), 0, 0, 255}, 4))
		if d.blits >= maxCommandBlits {
			t.Fatalf("update %d: %d copy commands in the command buffer", i, d.blits)
		}
	}
	if d.serial == first {
		t.Error("no submit for more updates than a command buffer takes")
	}
	f.requireIdle("at the end")
}

// TestLargeBufferUpdate updates a buffer that a recorded draw reads. A small buffer gets a new Vulkan
// buffer, so the draw before reads the old bytes. A buffer above maxPendingBytes waits for the draw
// and takes the bytes in place, so the memory of the device does not double.
func TestLargeBufferUpdate(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	desc := f.desc(deviceColorFS)
	desc.Scissor = true
	p := f.pipeline(desc)
	target := f.target()
	left, right := image.Rect(0, 0, deviceSide/2, deviceSide), image.Rect(deviceSide/2, 0, deviceSide, deviceSide)
	halves := func(l, r [4]byte) func(x, y int) [4]byte {
		return func(x, _ int) [4]byte {
			if x < deviceSide/2 {
				return l
			}
			return r
		}
	}
	for _, c := range []struct {
		name    string
		size    int
		inPlace bool
	}{
		{"small", 6 * deviceVertexStride, false},
		{"above the pending bytes of one command buffer", maxPendingBytes + 4096, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, err := d.NewBuffer(gpu3d.BufferDesc{Size: c.size, Usage: gpu3d.UsageVertex})
			f.must(err)
			defer b.Close()
			vb := b.(*bufferVulkan)
			f.must(vb.Update(0, quadBytes([3]float32{0, 1, 0})))
			call := f.call(target, p, vb)
			call.Scissor = left
			f.must(d.Draw(call))
			used, old := vb.used, vb.buffer
			if !d.inUse(used) {
				t.Fatal("the draw did not mark its vertex buffer")
			}
			f.must(vb.Update(0, quadBytes([3]float32{1, 0, 0})))
			if got := vb.buffer == old; got != c.inPlace {
				t.Errorf("the update kept the Vulkan buffer: %t, want %t", got, c.inPlace)
			}
			if c.inPlace && (d.inUse(used) || d.pendingBytes != 0 || len(d.retired) != 0) {
				t.Errorf("the update in place left the draw in use: %t, %d pending bytes, %d retired objects", d.inUse(used), d.pendingBytes, len(d.retired))
			}
			call.Scissor = right
			f.must(d.Draw(call))
			f.requireTexels("the two draws", target, halves(deviceGreen, deviceRed))
		})
	}
	f.requireIdle("at the end")
}

// errTestMemory is the error of an allocation that a test makes fail.
var errTestMemory = errors.New("vulkan: test: no memory")

// TestFailedWriteKeepsClear checks that a write of every texel that fails leaves the pending clear of
// its texture: an update without a staging buffer, and a copy with a draw without its pipeline or
// without its constants. The texture then still reads as the clear color.
func TestFailedWriteKeepsClear(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	pixels := bytes.Repeat(deviceRed[:], deviceSide*deviceSide)
	refuse := func(vkDeviceSize) error { return errTestMemory }

	t.Run("update", func(t *testing.T) {
		target := f.target()
		d.mem.refuse = refuse
		err := target.Update(target.bounds(), pixels, 4*deviceSide)
		d.mem.refuse = nil
		if !errors.Is(err, errTestMemory) {
			t.Fatalf("Update without memory: %v", err)
		}
		if !target.clear.color || target.clear.rgba != deviceBase {
			t.Errorf("the failed update left the pending clear %+v", target.clear)
		}
		f.requireColor("after the failed update", target, deviceBaseTexel)
		f.must(target.Update(target.bounds(), pixels, 4*deviceSide))
		f.requireColor("after the update", target, deviceRed)
	})

	t.Run("copy with a draw", func(t *testing.T) {
		src := f.texture(deviceSide, deviceSide, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
		f.must(src.Update(src.bounds(), pixels, 4*deviceSide))
		dst := f.target()
		flip := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: src.bounds(), FlipY: true}

		// The built-in pipeline fails. The device does not keep the failure.
		create := d.createPipeline
		calls := 0
		d.createPipeline = func(*vkGraphicsPipelineCreateInfo) (vkPipeline, error) {
			calls++
			return 0, vkResultError("vkCreateGraphicsPipelines", vkErrorOutOfHostMemory)
		}
		err := d.CopyTexture(flip)
		d.createPipeline = create
		if err == nil || calls != 1 || !strings.Contains(err.Error(), "built-in pipeline state") {
			t.Fatalf("CopyTexture without a pipeline: %v after %d calls", err, calls)
		}
		if dst.clear.rgba != deviceBase || !dst.clear.color {
			t.Errorf("the copy without a pipeline left the pending clear %+v", dst.clear)
		}

		// The constants of the draw have no chunk.
		if d.ring.cur != nil {
			t.Fatal("the ring has a chunk before the first constants of the test")
		}
		d.mem.refuse = refuse
		err = d.CopyTexture(flip)
		d.mem.refuse = nil
		if !errors.Is(err, errTestMemory) {
			t.Fatalf("CopyTexture without memory: %v", err)
		}
		if dst.clear.rgba != deviceBase || !dst.clear.color || d.pass.open {
			t.Errorf("the copy without constants left the pending clear %+v and a rendering: %t", dst.clear, d.pass.open)
		}
		f.requireColor("after the failed copies", dst, deviceBaseTexel)
		f.must(d.CopyTexture(flip))
		f.requireColor("after the copy", dst, deviceRed)
	})
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after the failures: %v", err)
	}
	f.requireIdle("at the end")
}

// TestCopyRows checks the copy with a draw texel by texel: a flip of a part of a texture into a part
// of another one, which keeps the texels around it.
func TestCopyRows(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	const side = 8
	src := f.texture(side, side, gpu3d.FormatBGRA8, gpu3d.UsageSampled)
	pixels := make([]byte, 4*side*side)
	for i := range side * side {
		copy(pixels[4*i:], []byte{byte(i), byte(2 * i), byte(3 * i), 255})
	}
	f.must(src.Update(src.bounds(), pixels, 4*side))
	dst := f.texture(side, side, gpu3d.FormatRGBA8, gpu3d.UsageRenderTarget)
	f.must(dst.Clear(deviceBase))
	c := gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(1, 2, 5, 7), DstOrigin: image.Pt(3, 1), FlipY: true}
	f.must(d.CopyTexture(c))
	rect := c.DstRect()
	f.requireTexels("flip of a part", dst, func(x, y int) [4]byte {
		if !image.Pt(x, y).In(rect) {
			return deviceBaseTexel
		}
		sx, sy := x-rect.Min.X+c.SrcRect.Min.X, c.SrcRect.Max.Y-1-(y-rect.Min.Y)
		i := sy*side + sx
		// The source holds B, G, R, A, and the destination R, G, B, A.
		return [4]byte{byte(3 * i), byte(2 * i), byte(i), 255}
	})
}

// TestNewPipelineErrors checks the errors of NewPipeline: a source without the header of a module, the
// failure record, a failure of the system, and the limits of an error text.
func TestNewPipelineErrors(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	good := f.desc(deviceColorFS)

	t.Run("no module", func(t *testing.T) {
		const secret = "SECRET-BYTES-OF-A-GUEST!"
		for _, source := range []string{secret, good.VertexSource[:16], good.VertexSource[:22], "\x03\x02\x23\x07" + secret[:15]} {
			for stage := range 2 {
				desc := good
				if stage == 0 {
					desc.VertexSource = source
				} else {
					desc.FragmentSource = source
				}
				_, err := d.NewPipeline(desc)
				if err == nil {
					t.Fatalf("NewPipeline took a source of %d bytes without a module", len(source))
				}
				if strings.Contains(err.Error(), "SECRET") {
					t.Errorf("the error holds bytes of the source: %v", err)
				}
			}
		}
		if d.failures.len() != 0 {
			t.Errorf("the failure record has %d entries for sources without a module", d.failures.len())
		}
	})

	t.Run("constant blend factor", func(t *testing.T) {
		desc := good
		desc.Blend = gpu3d.Blend{Enable: true, SrcRGB: 7, DstRGB: gpu3d.BlendZero, SrcA: gpu3d.BlendOne, DstA: gpu3d.BlendZero, WriteMask: 15}
		if _, err := d.NewPipeline(desc); err == nil || !strings.Contains(err.Error(), "constant blend factors") {
			t.Errorf("NewPipeline with a constant blend factor: %v", err)
		}
	})

	t.Run("divisor above the limit", func(t *testing.T) {
		limit := d.dev.info.maxVertexAttribDivisor
		d.dev.info.maxVertexAttribDivisor = 65535
		defer func() { d.dev.info.maxVertexAttribDivisor = limit }()
		desc := good
		desc.Attributes = []gpu3d.Attribute{
			{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
			{Slot: 1, Buffer: 1, Format: gpu3d.FormatRGB32F, Divisor: 65536},
		}
		if _, err := d.NewPipeline(desc); err == nil || !strings.Contains(err.Error(), "Divisor 65536") {
			t.Errorf("NewPipeline with a divisor above the limit: %v", err)
		}
		desc.Attributes[1].Divisor = 65535
		p, err := d.NewPipeline(desc)
		if err != nil {
			t.Fatalf("NewPipeline with the divisor 65535: %v", err)
		}
		p.Close()
		// The smallest limit of a device that the package opens takes the largest divisor of gpu3d.
		d.dev.info.maxVertexAttribDivisor = minVertexAttribDivisor
		desc.Attributes[1].Divisor = 65536
		if p, err = d.NewPipeline(desc); err != nil {
			t.Fatalf("NewPipeline with the divisor 65536 and the limit %d: %v", minVertexAttribDivisor, err)
		}
		p.Close()
	})

	create := d.createPipeline
	defer func() { d.createPipeline = create }()
	calls := 0
	fail := func(err error) {
		d.createPipeline = func(*vkGraphicsPipelineCreateInfo) (vkPipeline, error) {
			calls++
			return 0, err
		}
	}

	t.Run("failure record", func(t *testing.T) {
		calls = 0
		fail(vkResultError("vkCreateGraphicsPipelines", vkErrorInitializationFailed))
		_, first := d.NewPipeline(good)
		_, second := d.NewPipeline(good)
		if first == nil || second == nil || first.Error() != second.Error() || calls != 1 {
			t.Fatalf("two failures of one descriptor: %v and %v after %d calls of Vulkan", first, second, calls)
		}
		if errors.Is(first, gpu3d.ErrCompilerUnavailable) || !strings.HasPrefix(first.Error(), "vulkan: pipeline state: ") {
			t.Errorf("the failure is %v", first)
		}
		// Another state of the same modules is another pipeline.
		other := good
		other.CullFace = 2
		if _, err := d.NewPipeline(other); err == nil || calls != 2 {
			t.Errorf("a failure of another descriptor: %v after %d calls of Vulkan", err, calls)
		}
		// The record holds at most maxFailureEntries descriptors.
		for i := range maxFailureEntries + 40 {
			desc := good
			desc.Blend.WriteMask = uint8(i % 16)
			desc.CullFace = uint8(i / 16 % 3)
			desc.FrontCCW = i/48%2 == 1
			desc.Scissor = i/96%2 == 1
			desc.Topology = gpu3d.Topology(i / 192 % 3)
			if _, err := d.NewPipeline(desc); err == nil {
				t.Fatal("NewPipeline did not fail")
			}
		}
		if n := d.failures.len(); n != maxFailureEntries {
			t.Errorf("the failure record has %d entries, want %d", n, maxFailureEntries)
		}
		// The device creates the pipeline of a descriptor that is not in the record.
		d.createPipeline = create
		d.failures.reset()
		p, err := d.NewPipeline(good)
		if err != nil {
			t.Fatalf("NewPipeline after the reset of the record: %v", err)
		}
		p.Close()
	})

	t.Run("failure of the system", func(t *testing.T) {
		for _, res := range []vkResult{vkErrorOutOfHostMemory, vkErrorOutOfDeviceMemory, vkErrorUnknown} {
			calls = 0
			fail(vkResultError("vkCreateGraphicsPipelines", res))
			_, first := d.NewPipeline(good)
			_, second := d.NewPipeline(good)
			if !errors.Is(first, gpu3d.ErrCompilerUnavailable) || !errors.Is(second, gpu3d.ErrCompilerUnavailable) || calls != 2 {
				t.Errorf("result %d: %v and %v after %d calls of Vulkan, want two errors of the compiler", res, first, second, calls)
			}
		}
		if d.failures.len() != 0 {
			t.Errorf("the failure record has %d entries for failures of the system", d.failures.len())
		}
	})

	t.Run("error text", func(t *testing.T) {
		fail(errors.New("bad\x00 \x1b[31mtext\xff " + strings.Repeat("é", 4000)))
		_, err := d.NewPipeline(good)
		if err == nil {
			t.Fatal("NewPipeline did not fail")
		}
		text := err.Error()
		if len(text) > maxErrorBytes || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
			t.Errorf("the error has %d bytes, valid UTF-8: %t: %q", len(text), utf8.ValidString(text), text[:40])
		}
		d.failures.reset()
	})
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after the failures: %v", err)
	}
}

// pipelineBuilds counts the Vulkan pipelines that a device creates, and it keeps the vertex input of each
// one.
type pipelineBuilds struct {
	calls int
	// strides holds the stride of each vertex buffer binding of each pipeline, by the number of the
	// binding.
	strides []map[uint32]uint32
	// dynamic tells for each pipeline that the stride of its vertex buffers is a dynamic state.
	dynamic []bool
}

// watchPipelines makes the device d count the Vulkan pipelines that it creates until the end of the
// test. Each call of the function that creates a pipeline is one vkCreateGraphicsPipelines.
func watchPipelines(t *testing.T, d *DeviceVulkan) *pipelineBuilds {
	t.Helper()
	create := d.createPipeline
	w := &pipelineBuilds{}
	d.createPipeline = func(info *vkGraphicsPipelineCreateInfo) (vkPipeline, error) {
		w.calls++
		input := (*vkPipelineVertexInputStateCreateInfo)(info.pVertexInputState)
		strides := map[uint32]uint32{}
		for _, b := range unsafe.Slice((*vkVertexInputBindingDescription)(input.pVertexBindingDescriptions), input.vertexBindingDescriptionCount) {
			strides[b.binding] = b.stride
		}
		w.strides = append(w.strides, strides)
		state := (*vkPipelineDynamicStateCreateInfo)(info.pDynamicState)
		states := unsafe.Slice((*uint32)(state.pDynamicStates), state.dynamicStateCount)
		w.dynamic = append(w.dynamic, slices.Contains(states, vkDynamicStateVertexInputBindingStride))
		return create(info)
	}
	t.Cleanup(func() { d.createPipeline = create })
	return w
}

// TestStaticStridePipeline draws with pipelines that fix the strides of their vertex buffers, one of
// which is below the size of its attribute. Such a pipeline is one Vulkan pipeline with the stride of
// each buffer, and NewPipeline creates it. A draw creates no Vulkan pipeline: it gives the strides of
// its pipeline, or the device refuses it. So the caller, which makes one pipeline for each set of
// strides, bounds the number of the Vulkan pipelines.
func TestStaticStridePipeline(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	builds := watchPipelines(t, d)
	desc := f.desc(deviceColorFS)
	desc.Attributes = []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Format: gpu3d.FormatRGB32F},
	}
	plain := f.pipeline(desc)
	// The color buffer has the stride 4, below the 12 bytes of its attribute, so the pipeline also fixes
	// the stride of the position buffer.
	fixedDesc := func(stride int) gpu3d.PipelineDesc {
		fixed := desc
		fixed.StaticStrideMode = true
		fixed.StaticStrides[0], fixed.StaticStrides[1] = stride, 4
		return fixed
	}
	cycle := []int{8, 12, 16, 20, 24}
	fixed := map[int]*pipelineVulkan{}
	for _, stride := range cycle {
		fixed[stride] = f.pipeline(fixedDesc(stride))
	}
	if builds.calls != 1+len(cycle) {
		t.Fatalf("%d Vulkan pipelines for %d pipelines", builds.calls, 1+len(cycle))
	}
	if !plain.dynamicStride || plain.staticStrideMode || plain.handle == 0 || !builds.dynamic[0] || !maps.Equal(builds.strides[0], map[uint32]uint32{0: 0, 1: 0}) {
		t.Errorf("the pipeline without a static stride: dynamic stride %t and %t of Vulkan, static stride mode %t, strides %v", plain.dynamicStride, builds.dynamic[0], plain.staticStrideMode, builds.strides[0])
	}
	for i, stride := range cycle {
		p := fixed[stride]
		if want := map[uint32]uint32{0: uint32(stride), 1: 4}; p.dynamicStride || !p.staticStrideMode || p.handle == 0 || builds.dynamic[1+i] || !maps.Equal(builds.strides[1+i], want) {
			t.Errorf("the pipeline with the strides %d and 4: dynamic stride %t and %t of Vulkan, static stride mode %t, strides %v", stride, p.dynamicStride, builds.dynamic[1+i], p.staticStrideMode, builds.strides[1+i])
		}
	}

	// Each vertex reads three of these floats. With the stride 4, the vertex i starts at the float i.
	colors := f.buffer(bytes.Repeat(floatBytes(1), 24), gpu3d.UsageVertex)
	positionBuffers := map[int]*bufferVulkan{}
	positions := func(stride int) *bufferVulkan {
		if b, ok := positionBuffers[stride]; ok {
			return b
		}
		data := make([]byte, 6*stride)
		for i, p := range [][2]float32{{-1, -1}, {1, -1}, {-1, 1}, {-1, 1}, {1, -1}, {1, 1}} {
			copy(data[i*stride:], floatBytes(p[0], p[1]))
		}
		positionBuffers[stride] = f.buffer(data, gpu3d.UsageVertex)
		return positionBuffers[stride]
	}
	target := f.target()
	draw := func(p *pipelineVulkan, stride, colorStride int) error {
		c := f.call(target, p, positions(stride))
		c.VertexBuffers = []gpu3d.VertexBuffer{{Buffer: c.VertexBuffers[0].Buffer, Stride: stride}, {Buffer: colors, Stride: colorStride}}
		return d.Draw(c)
	}
	for _, stride := range cycle {
		f.must(target.Clear(deviceBase))
		f.must(draw(fixed[stride], stride, 4))
		f.requireColor(fmt.Sprintf("stride %d", stride), target, deviceWhite)
	}

	// 513 draws that go around the five sets of strides create no Vulkan pipeline, with the pipeline of
	// each set, and with one pipeline, which refuses the four other sets.
	created := builds.calls
	f.must(target.Clear(deviceBase))
	refused := 0
	for i := range 513 {
		stride := cycle[i%len(cycle)]
		f.must(draw(fixed[stride], stride, 4))
		if err := draw(fixed[8], stride, 4); stride == 8 {
			f.must(err)
		} else if err == nil || !strings.Contains(err.Error(), "DrawCall.VertexBuffers[0].Stride is "+fmt.Sprint(stride)) || !strings.Contains(err.Error(), "StaticStrides[0] 8") {
			t.Fatalf("draw %d: a draw with the stride %d and a pipeline with the stride 8: %v", i, stride, err)
		} else {
			refused++
		}
	}
	if builds.calls != created || refused != 410 {
		t.Errorf("1026 draws created %d Vulkan pipelines and the device refused %d of them, want 0 and 410", builds.calls-created, refused)
	}
	f.requireColor("the 513 draws", target, deviceWhite)

	// A draw gives the static stride of each buffer, and no other one.
	if err := draw(fixed[8], 8, 12); err == nil || !strings.Contains(err.Error(), "StaticStrides[1] 4") {
		t.Errorf("a draw with another stride than the static one: %v", err)
	}
	if err := draw(fixed[8], 8, 0); err == nil || !strings.Contains(err.Error(), "StaticStrides[1] 4") {
		t.Errorf("a draw with the stride 0 and the static stride 4: %v", err)
	}
	// A pipeline with the dynamic stride refuses a stride below its attributes, and it takes 0, with
	// which each vertex reads the first bytes of the buffer.
	if err := draw(plain, 4, 12); err == nil || !strings.Contains(err.Error(), "StaticStrides[0]") {
		t.Errorf("a draw with a stride below the attributes: %v", err)
	}
	f.must(draw(plain, 8, 4+8))
	f.must(draw(plain, 8, 0))
	f.requireColor("the last draws", target, deviceWhite)

	// The draws of two kinds of pipelines share one command buffer and one rendering.
	f.must(draw(fixed[8], 8, 4))
	f.must(draw(plain, 8, 12))
	f.must(draw(fixed[12], 12, 4))
	f.must(draw(plain, 12, 12))
	f.requireColor("the mixed draws", target, deviceWhite)
	if builds.calls != created {
		t.Errorf("the draws created %d Vulkan pipelines", builds.calls-created)
	}
	f.requireIdle("at the end")
}

// TestStaticStrideZero creates the pipeline of a draw in which one vertex buffer has a short stride and
// the other one has the stride 0 with an attribute that ends at byte 2060 of a vertex, above the largest
// stride of 2048. The Vulkan pipeline takes the stride 0 of the descriptor for that buffer. It takes no
// stride that the device makes up from the end of the attribute, which a device with the limit 2048
// refuses. A pipeline without a static stride sets no stride at all.
func TestStaticStrideZero(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	builds := watchPipelines(t, d)
	desc := f.desc(deviceColorFS)
	desc.Attributes = []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Offset: 2044, Format: gpu3d.FormatRGBA32F},
	}
	const end = 2044 + 16
	plain := f.pipeline(desc)
	fixedDesc := desc
	fixedDesc.StaticStrideMode = true
	fixedDesc.StaticStrides[0] = 4 // below the 8 bytes of a position; the stride of buffer 1 is 0
	fixed := f.pipeline(fixedDesc)
	if fixed.ends[1] != end || builds.calls != 2 {
		t.Fatalf("the attributes of buffer 1 end at %d after %d Vulkan pipelines, want %d and 2", fixed.ends[1], builds.calls, end)
	}
	for i, want := range []map[uint32]uint32{{0: 0, 1: 0}, {0: 4, 1: 0}} {
		if !maps.Equal(builds.strides[i], want) || builds.dynamic[i] != (i == 0) {
			t.Errorf("Vulkan pipeline %d: strides %v with the dynamic stride %t, want %v", i, builds.strides[i], builds.dynamic[i], want)
		}
		for binding, stride := range builds.strides[i] {
			if stride > minVertexInputBindingStride {
				t.Errorf("Vulkan pipeline %d: the stride %d of the binding %d is above the limit %d", i, stride, binding, minVertexInputBindingStride)
			}
		}
	}

	// One triangle covers the target. With the stride 4, the vertex i reads the floats i and i+1.
	color := make([]byte, end)
	copy(color[2044:], floatBytes(1, 1, 1, 1))
	colors := f.buffer(color, gpu3d.UsageVertex)
	target := f.target()
	draw := func(p *pipelineVulkan, positions []float32, stride int) error {
		c := f.call(target, p, f.buffer(floatBytes(positions...), gpu3d.UsageVertex))
		c.VertexBuffers = []gpu3d.VertexBuffer{{Buffer: c.VertexBuffers[0].Buffer, Stride: stride}, {Buffer: colors}}
		c.Count = 3
		return d.Draw(c)
	}
	f.must(draw(fixed, []float32{-1, -1, 3, -1}, 4))
	f.requireColor("the stride 4 and the static stride 0", target, deviceWhite)
	f.must(target.Clear(deviceBase))
	f.must(draw(plain, []float32{-1, -1, -1, 3, 3, -1}, 8))
	f.requireColor("the stride 8 and the stride 0 of the draw", target, deviceWhite)
	// The static stride 0 is a stride as each other one.
	if err := draw(fixed, []float32{-1, -1, -1, 3, 3, -1}, 8); err == nil || !strings.Contains(err.Error(), "StaticStrides[0] 4") {
		t.Errorf("a draw with the stride 8 and the static stride 4: %v", err)
	}
	f.requireIdle("at the end")
}

// TestDrawRefusals checks the draws that only the Vulkan device refuses: a topology that is not the
// one of the pipeline, and a viewport outside the limits of the driver. A refused draw records nothing.
func TestDrawRefusals(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceColorFS))
	vb := f.quad([3]float32{0, 1, 0})
	target := f.target()

	c := f.call(target, p, vb)
	c.Topology = gpu3d.TopologyLines
	if err := d.Draw(c); err == nil || !strings.Contains(err.Error(), "DrawCall.Topology") {
		t.Errorf("a draw of lines with a pipeline of triangles: %v", err)
	}

	limits := &d.dev.info.properties.limits
	saved := *limits
	if limits.maxViewportDimensions[0] < 8192 || limits.maxViewportDimensions[1] < 8192 || limits.viewportBoundsRange[0] > -4096 || limits.viewportBoundsRange[1] < 4095 {
		t.Fatalf("the device has the viewport limits %v and %v", limits.maxViewportDimensions, limits.viewportBoundsRange)
	}
	// The test gives the device smaller limits than the driver has, so the driver takes each viewport
	// that the device does not refuse.
	limits.maxViewportDimensions = [2]uint32{8192, 8192}
	limits.viewportBoundsRange = [2]float32{-4096, 4095}
	// Each viewport covers a part of the target: the device draws nothing for the others.
	for _, v := range []gpu3d.Viewport{
		{W: 8193, H: 16, MaxZ: 1},
		{W: 16, H: 8193, MaxZ: 1},
		{X: -4097, W: 4200, H: 16, MaxZ: 1},
		{Y: -4097, W: 16, H: 4200, MaxZ: 1},
		{W: 4096, H: 16, MaxZ: 1},
		{W: 16, H: 4096, MaxZ: 1},
	} {
		c := f.call(target, p, vb)
		c.Viewport = v
		if err := d.Draw(c); err == nil || !strings.Contains(err.Error(), "viewport") {
			t.Errorf("a draw with the viewport %+v: %v", v, err)
		}
	}
	// A viewport at the limits draws, and a viewport that does not touch the target draws nothing.
	for _, v := range []gpu3d.Viewport{
		{X: -4096, Y: -4096, W: 8191, H: 8191, MaxZ: 1},
		{X: -4097, Y: -4097, W: 2048, H: 2048, MaxZ: 1},
	} {
		f.must(target.Clear(deviceBase))
		c := f.call(target, p, vb)
		c.Viewport = v
		f.must(d.Draw(c))
		if v.X+v.W <= 0 {
			f.requireColor("the viewport beside the target", target, deviceBaseTexel)
		} else {
			f.requireColor("the viewport around the target", target, deviceGreen)
		}
	}
	*limits = saved

	// An empty viewport and a draw without a vertex do nothing, also with what a draw would refuse.
	f.must(target.Clear(deviceBase))
	c = f.call(target, p, vb)
	c.Viewport.W = 0
	f.must(d.Draw(c))
	c = f.call(target, p, vb)
	c.Count = 0
	f.must(d.Draw(c))
	f.requireColor("after the empty draws", target, deviceBaseTexel)
	if d.draws != 0 {
		t.Errorf("%d draws in the command buffer after the refusals", d.draws)
	}
}

// TestSamplerCache checks the keys of the sampler cache, its limit, and the samplers that leave it
// while a recorded draw reads them.
func TestSamplerCache(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	limit := d.dev.info.properties.limits.maxSamplerLodBias
	if limit < 2 {
		t.Fatalf("maxSamplerLodBias is %g", limit)
	}
	near, linear, border := gpu3d.FilterNearest, gpu3d.FilterLinear, gpu3d.WrapClampToBorder
	for _, c := range []struct {
		name string
		desc gpu3d.SamplerDesc
		want samplerKey
		fail string
	}{
		{name: "zero value", want: samplerKey{}},
		{name: "unused border", desc: gpu3d.SamplerDesc{WrapR: border, Border: [4]float32{0.25, 0.5, 0.75, 1}}, want: samplerKey{}},
		{name: "transparent border", desc: gpu3d.SamplerDesc{WrapS: border}, want: samplerKey{wrapS: border, border: vkBorderColorFloatTransparentBlack}},
		{name: "black border", desc: gpu3d.SamplerDesc{WrapT: border, Border: [4]float32{0, 0, 0, 1}}, want: samplerKey{wrapT: border, border: vkBorderColorFloatOpaqueBlack}},
		{name: "white border", desc: gpu3d.SamplerDesc{WrapS: border, Border: [4]float32{1, 1, 1, 1}}, want: samplerKey{wrapS: border, border: vkBorderColorFloatOpaqueWhite}},
		{name: "other border", desc: gpu3d.SamplerDesc{WrapS: border, Border: [4]float32{0.25, 0.5, 0.75, 1}}, fail: "border color"},
		{name: "bias with one filter", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: linear, LODBias: 3, MaxLOD: 8}, want: samplerKey{min: linear, mag: linear}},
		{name: "levels at or below 0", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, LODBias: 3, MinLOD: -4}, want: samplerKey{min: near, mag: near}},
		{name: "levels above 0", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, LODBias: -3, MinLOD: 1, MaxLOD: 4}, want: samplerKey{min: linear, mag: linear}},
		{name: "bias with two filters", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, LODBias: 1.5, MaxLOD: 4}, want: samplerKey{min: linear, mag: near, bias: 1.5}},
		{name: "no bias with two filters", desc: gpu3d.SamplerDesc{MinFilter: near, MagFilter: linear, MaxLOD: 4}, want: samplerKey{min: near, mag: linear}},
		{name: "bias above the limit", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, LODBias: limit + 1, MaxLOD: 4}, fail: "LODBias"},
		{name: "bias below the limit", desc: gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, LODBias: -limit - 1, MaxLOD: 4}, fail: "LODBias"},
	} {
		got, err := d.samplerKeyOf(c.desc)
		switch {
		case c.fail != "":
			if err == nil || !strings.Contains(err.Error(), c.fail) {
				t.Errorf("%s: error %v, want one of %q", c.name, err, c.fail)
			}
		case err != nil || got != c.want:
			t.Errorf("%s: key %+v, error %v, want %+v", c.name, got, err, c.want)
		}
	}

	// More states than the cache holds. No recorded draw reads them, so each one goes at once.
	biased := func(i int) gpu3d.SamplerDesc {
		return gpu3d.SamplerDesc{MinFilter: linear, MagFilter: near, MaxLOD: 4, LODBias: float32(i) / 512}
	}
	for i := range 3 * maxStateCache {
		d.reserveSamplers()
		if _, err := d.samplerOf(biased(i)); err != nil {
			t.Fatal(err)
		}
		if len(d.samplers) > maxStateCache || d.retiredSamplers != 0 {
			t.Fatalf("state %d: %d samplers in the cache, %d retired", i, len(d.samplers), d.retiredSamplers)
		}
	}

	// A sampler of a recorded draw lives until the GPU ran the draw.
	p := f.pipeline(f.desc(deviceSampleFS))
	vb := f.quad([3]float32{})
	target := f.target()
	tex := f.texture(1, 1, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
	f.must(tex.Update(tex.bounds(), deviceRed[:], 4))
	c := f.call(target, p, vb)
	c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: biased(1)}}
	f.must(d.Draw(c))
	d.retireSamplers()
	if len(d.samplers) != 0 || d.retiredSamplers != 1 {
		t.Errorf("%d samplers in the cache and %d retired after the cache lost its states, want 0 and 1", len(d.samplers), d.retiredSamplers)
	}
	f.must(d.Draw(c))
	f.requireColor("the draws with a sampler", target, deviceRed)

	// The limit of the driver counts the retired samplers, and the device waits for them.
	f.must(d.Draw(c))
	d.retireSamplers()
	limits := &d.dev.info.properties.limits
	saved := limits.maxSamplerAllocationCount
	limits.maxSamplerAllocationCount = 3
	d.reserveSamplers()
	// The blank sampler, the retired one, and this one are three.
	if _, err := d.samplerOf(biased(2)); err != nil || d.retiredSamplers != 1 {
		t.Errorf("a sampler at the limit of the driver: %v, with %d retired samplers", err, d.retiredSamplers)
	}
	if _, err := d.samplerOf(biased(3)); err != nil || d.retiredSamplers != 0 {
		t.Errorf("a sampler that waits for a retired one: %v, with %d retired samplers", err, d.retiredSamplers)
	}
	if _, err := d.samplerOf(biased(4)); err == nil || !strings.Contains(err.Error(), "limit of the driver") {
		t.Errorf("a sampler above the limit of the driver: %v", err)
	}
	limits.maxSamplerAllocationCount = saved
	f.requireIdle("at the end")
}

// TestDescriptorPools draws with more descriptor sets in one command buffer than one pool holds. The
// slot of the command buffer adds pools, and it keeps maxIdlePools of them when the GPU ran the draws.
func TestDescriptorPools(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	vb := f.quad([3]float32{})
	const w, h = 32, 8
	desc := f.desc(deviceSampleFS)
	desc.Scissor = true
	p := f.pipeline(desc)
	target := f.texture(w, h, gpu3d.FormatRGBA8, gpu3d.UsageRenderTarget)
	nearest := gpu3d.SamplerDesc{WrapS: gpu3d.WrapClampToEdge, WrapT: gpu3d.WrapClampToEdge}
	texel := func(i int) [4]byte { return [4]byte{byte(i), byte(255 - i), byte(i * 3), 255} }
	textures := make([]*textureVulkan, w*h)
	for i := range textures {
		textures[i] = f.texture(1, 1, gpu3d.FormatRGBA8, gpu3d.UsageSampled)
		want := texel(i)
		f.must(textures[i].Update(image.Rect(0, 0, 1, 1), want[:], 4))
	}
	draws := func() {
		t.Helper()
		for i, tex := range textures {
			c := f.call(target, p, vb)
			c.Scissor = image.Rect(i%w, i/w, i%w+1, i/w+1)
			c.FSTextures = []gpu3d.TextureBinding{{Texture: tex, Sampler: nearest}}
			f.must(d.Draw(c))
		}
	}
	// The first read of a texture after its update needs a barrier, which ends the rendering. So the
	// first draws take many renderings and command buffers, and the draws after them take one.
	draws()
	d.flush()
	serial := d.serial
	for round := range 2 {
		draws()
		if d.serial != serial || d.cur == nil {
			t.Fatalf("round %d: the draws took %d command buffers", round, d.serial-serial+1)
		}
		// One set of the vertex stage, and one of the fragment stage for each texture. The second round
		// takes the sets of the first one.
		if sets, pools := len(d.cur.sets), len(d.cur.pools); sets != w*h+1 || pools != (w*h+1+setsPerPool-1)/setsPerPool {
			t.Fatalf("round %d: %d sets in %d pools, want %d sets in %d pools", round, sets, pools, w*h+1, (w*h+1+setsPerPool-1)/setsPerPool)
		}
	}
	f.requireTexels("one texture for each texel", target, func(x, y int) [4]byte { return texel(y*w + x) })
	f.requireIdle("at the end")
}

// TestDeviceLost checks a device after a Vulkan function reported its loss: each call returns the
// same error with a limited text, a resource still closes, and Close leaves no object.
func TestDeviceLost(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceColorFS))
	vb := f.quad([3]float32{0, 1, 0})
	target := f.target()
	other := f.target()
	f.must(d.Draw(f.call(target, p, vb)))
	d.flush()
	f.must(d.Draw(f.call(other, p, vb))) // an open command buffer with a rendering
	if err := d.Lost(); err != nil {
		t.Fatalf("Lost before the loss: %v", err)
	}

	// Another error of Vulkan is not a loss.
	if err := d.check(vkResultError("vkCreateBuffer", vkErrorOutOfDeviceMemory)); err == nil || d.Lost() != nil {
		t.Fatalf("an error without a loss: %v, Lost %v", err, d.Lost())
	}
	lost := d.check(fmt.Errorf("wrapped\x00 %s: %w", strings.Repeat("é", 4000), vkResultError("vkQueueSubmit2", vkErrorDeviceLost)))
	if lost == nil || d.Lost() == nil || lost.Error() != d.Lost().Error() {
		t.Fatalf("check of a lost device: %v, Lost %v", lost, d.Lost())
	}
	text := lost.Error()
	if len(text) > maxErrorBytes || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) || !strings.HasPrefix(text, "vulkan: the device is lost: ") {
		t.Errorf("the error of the loss has %d bytes: %q", len(text), text[:60])
	}
	// The first reason stays.
	d.fail(errors.New("second"))
	if d.Lost().Error() != text {
		t.Errorf("a second failure changed the error to %v", d.Lost())
	}

	same := func(what string, err error) {
		t.Helper()
		if err == nil || err.Error() != text {
			t.Errorf("%s after the loss: %v", what, err)
		}
	}
	_, err := d.NewBuffer(gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex})
	same("NewBuffer", err)
	_, err = d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	same("NewTexture", err)
	_, err = d.NewPipeline(f.desc(deviceColorFS))
	same("NewPipeline", err)
	same("Draw", d.Draw(f.call(target, p, vb)))
	same("CopyTexture", d.CopyTexture(gpu3d.TextureCopy{Src: target, Dst: other, SrcRect: target.bounds()}))
	same("Buffer.Update", vb.Update(0, []byte{1, 2, 3, 4}))
	same("Texture.Update", target.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 4))
	same("Texture.Clear", target.Clear(deviceBase))
	_, err = target.Read(target.bounds(), 4*deviceSide)
	same("Texture.Read", err)

	// A resource closes, and the close of the device destroys what the lost command buffer used.
	other.Close()
	vb.Close()
	d.Close()
	if err := d.Lost(); err != nil {
		t.Errorf("Lost after Close: %v", err)
	}
	if _, err := d.NewBuffer(gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex}); !errors.Is(err, errDeviceClosed) {
		t.Errorf("NewBuffer after Close: %v", err)
	}
	target.Close()
	p.Close()
}

// TestLostCommandBuffer loses the device at the wait for a command buffer, as a failed fence does. A
// read then returns the error and no texel.
func TestLostCommandBuffer(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceColorFS))
	vb := f.quad([3]float32{0, 1, 0})
	target := f.target()
	f.must(d.Draw(f.call(target, p, vb)))
	d.afterWait = func() { d.fail(vkResultError("vkWaitForFences", vkErrorDeviceLost)) }
	got, err := target.Read(target.bounds(), 4*deviceSide)
	if got != nil || err == nil || !strings.Contains(err.Error(), "the device is lost") {
		t.Fatalf("Read of a lost command buffer: %d bytes, error %v", len(got), err)
	}
	if lost := d.Lost(); lost == nil || lost.Error() != err.Error() {
		t.Errorf("Lost = %v, want %v", lost, err)
	}
	d.afterWait = nil
}

// TestDeviceSelection checks the choice of the physical device. Without the software option the
// device never runs on the CPU, and a machine with only such a device gets an error that names the
// environment variable.
func TestDeviceSelection(t *testing.T) {
	for i, deviceType := range []uint32{vkPhysicalDeviceTypeDiscreteGpu, vkPhysicalDeviceTypeIntegratedGpu, vkPhysicalDeviceTypeVirtualGpu, vkPhysicalDeviceTypeOther} {
		if got := deviceRank(deviceType); got != i {
			t.Errorf("deviceRank(%d) = %d, want %d", deviceType, got, i)
		}
	}
	lib := testLibrary(t)
	in, err := newInstance(instanceOptions{})
	if err != nil {
		unavailable(t, "%v", err)
	}
	defer in.destroy()
	_ = lib

	hardware, hardwareErr := selectPhysicalDevice(in, false)
	software, softwareErr := selectPhysicalDevice(in, true)
	if hardwareErr != nil && softwareErr != nil {
		if !errors.Is(hardwareErr, errors.ErrUnsupported) || !errors.Is(softwareErr, errors.ErrUnsupported) {
			t.Errorf("the errors of a machine without a device: %v and %v", hardwareErr, softwareErr)
		}
		unavailable(t, "%v", softwareErr)
	}
	if hardware != nil && hardware.software() {
		t.Errorf("without the software option the device is %q, which runs on the CPU", hardware.name)
	}
	if software != nil && !software.software() {
		t.Errorf("with the software option the device is %q, which does not run on the CPU", software.name)
	}
	if softwareErr != nil && !errors.Is(softwareErr, errors.ErrUnsupported) {
		t.Errorf("the error without a device on the CPU: %v", softwareErr)
	}
	if hardwareErr != nil {
		text := hardwareErr.Error()
		if !errors.Is(hardwareErr, errors.ErrUnsupported) || !strings.Contains(text, envDevice+"=cpu") || !strings.Contains(text, software.name) {
			t.Errorf("the error with only a device on the CPU: %v", hardwareErr)
		}
	}

	// NewDeviceVulkan reads the environment variable and the option.
	t.Setenv(envDevice, "")
	t.Setenv(envDeviceValidation, "0")
	d, err := NewDeviceVulkan(DeviceVulkanOptions{})
	if (err == nil) != (hardware != nil) {
		t.Errorf("NewDeviceVulkan without options: %v, and the selection gave %v", err, hardwareErr)
	}
	if err == nil {
		if d.AdapterName() != hardware.name || d.inst.validation {
			t.Errorf("the device is %q with validation %t, want %q without", d.AdapterName(), d.inst.validation, hardware.name)
		}
		d.Close()
	} else if !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("NewDeviceVulkan without a device on a GPU: %v", err)
	}
	for _, c := range []struct {
		name string
		env  string
		opts DeviceVulkanOptions
	}{{"option", "", DeviceVulkanOptions{Software: true}}, {"environment", "cpu", DeviceVulkanOptions{}}} {
		t.Setenv(envDevice, c.env)
		d, err := NewDeviceVulkan(c.opts)
		if (err == nil) != (software != nil) {
			t.Errorf("%s: NewDeviceVulkan: %v, and the selection gave %v", c.name, err, softwareErr)
		}
		if err == nil {
			if d.AdapterName() != software.name || !d.dev.info.software() {
				t.Errorf("%s: the device is %q", c.name, d.AdapterName())
			}
			if d.ShaderLanguage() != gpu3d.ShaderSPIRV || !d.RequiresVertexBoundsCheck() {
				t.Errorf("%s: shader language %d, bounds check %t", c.name, d.ShaderLanguage(), d.RequiresVertexBoundsCheck())
			}
			d.Close()
			d.Close()
		}
	}
}

// TestDepthFormat checks the format of the depth textures and the estimate of their memory.
func TestDepthFormat(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	desc := gpu3d.TextureDesc{Width: 256, Height: 256, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled}
	color := gpu3d.TextureDesc{Width: 256, Height: 256, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}
	if got := d.TextureMemoryBytes(color); got != color.MemoryBytes() {
		t.Errorf("TextureMemoryBytes of a color texture = %d, want %d", got, color.MemoryBytes())
	}
	features := d.inst.formatProperties(d.dev.info.handle, d.depthFormat).optimalTilingFeatures
	if features&depthFormatFeatures != depthFormatFeatures {
		t.Errorf("the depth format %d has the features %#x", d.depthFormat, features)
	}
	switch d.depthFormat {
	case vkFormatD24UnormS8Uint:
		if got := d.TextureMemoryBytes(desc); got != desc.MemoryBytes() || !d.depthLinear {
			t.Errorf("24 bits of depth: TextureMemoryBytes = %d, want %d; linear filter %t", got, desc.MemoryBytes(), d.depthLinear)
		}
	case vkFormatD32SfloatS8Uint:
		if got, want := d.TextureMemoryBytes(desc), 2*gpu3d.TiledBytes(256, 256, gpu3d.FormatD24S8); got != want {
			t.Errorf("32 bits of depth: TextureMemoryBytes = %d, want %d", got, want)
		}
	default:
		t.Errorf("the depth format is %d", d.depthFormat)
	}
	// The other format gives the other estimate.
	saved := d.depthFormat
	d.depthFormat = vkFormatD32SfloatS8Uint
	if got, want := d.TextureMemoryBytes(desc), 2*gpu3d.TiledBytes(256, 256, gpu3d.FormatD24S8); got != want || want <= desc.MemoryBytes() {
		t.Errorf("TextureMemoryBytes with 32 bits of depth = %d, want %d, above %d", got, want, desc.MemoryBytes())
	}
	d.depthFormat = saved
	tex := f.texture(4, 4, gpu3d.FormatD24S8, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
	if tex.format != d.depthFormat || tex.sampleView == 0 || tex.sampleView == tex.view || tex.aspects() != vkImageAspectDepthBit|vkImageAspectStencilBit {
		t.Errorf("a depth texture has the format %d, the views %#x and %#x", tex.format, tex.view, tex.sampleView)
	}
}

// TestUniformBlockBytes checks the size of the constants that the device reads from a module.
func TestUniformBlockBytes(t *testing.T) {
	words := func(text string, stage ir.ShaderStage, entry string) []uint32 {
		t.Helper()
		w, _ := compileWGSL(t, text, stage, entry)
		return w
	}
	table := deviceIO + `
struct FSConstants {
	head: vec4<f32>,
	m: mat4x4<f32>,
	c: array<vec4<f32>, 100>,
	last: f32,
}
@group(1) @binding(0) var<uniform> fc: FSConstants;
@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return fc.c[3] + fc.head + fc.m[1] + vec4<f32>(fc.last);
}
`
	largest := deviceIO + `
struct FSConstants {
	c: array<vec4<f32>, 4096>,
}
@group(1) @binding(0) var<uniform> fc: FSConstants;
@fragment
fn fs_main(i: VSOut) -> @location(0) vec4<f32> {
	return fc.c[i32(i.pos.x)];
}
`
	for _, c := range []struct {
		name  string
		words []uint32
		set   uint32
		want  int
	}{
		{"no constants", words(deviceColorFS, ir.StageFragment, "fs_main"), 1, 0},
		{"one vector", words(deviceTintFS, ir.StageFragment, "fs_main"), 1, 16},
		{"one vector, other set", words(deviceTintFS, ir.StageFragment, "fs_main"), 0, 0},
		{"texture and sampler only", words(deviceSampleFS, ir.StageFragment, "fs_main"), 1, 0},
		{"structure", words(table, ir.StageFragment, "fs_main"), 1, 16 + 64 + 1600 + 4},
		{"largest", words(largest, ir.StageFragment, "fs_main"), 1, maxConstantBytes},
		{"vertex stage", words(deviceVS, ir.StageVertex, "vs_main"), 0, 0},
	} {
		if got, ok := uniformBlockBytes(c.words, c.set); !ok || got != c.want {
			t.Errorf("%s: %d bytes, known %t, want %d", c.name, got, ok, c.want)
		}
	}
	if n, err := constantBytes(words(table, ir.StageFragment, "fs_main"), 1, "fragment"); err != nil || n != 1696 {
		t.Errorf("constantBytes of the structure = %d, %v, want 1696", n, err)
	}
	// A module that ends in an instruction is not a module that the function can read.
	tint := words(deviceTintFS, ir.StageFragment, "fs_main")
	if _, ok := uniformBlockBytes(append(tint[:len(tint):len(tint)], 0x00050000|spirvOpDecorate), 1); ok {
		t.Error("uniformBlockBytes read a module with a cut instruction")
	}
	if n, err := constantBytes(append(tint[:len(tint):len(tint)], 0), 1, "fragment"); err != nil || n != maxConstantBytes {
		t.Errorf("constantBytes of a module that the device cannot read = %d, %v, want the largest block", n, err)
	}
	if _, err := spirvWords("\x03\x02\x23\x07"); err == nil {
		t.Error("spirvWords took four bytes as a module")
	}
}

// TestCopyModules gives the built-in modules of a texture copy to spirv-val with the rules of Vulkan
// 1.3. The test needs spirv-val in PATH, or its command in the environment variable GGFX_SPIRV_VAL.
func TestCopyModules(t *testing.T) {
	program, err := copyModules()
	if err != nil {
		t.Fatal(err)
	}
	if program.vsEntry == "" || program.fsEntry == "" || len(program.vs) < spirvHeaderWords || len(program.fs) < spirvHeaderWords {
		t.Fatalf("the built-in modules have %d and %d words with the entry points %q and %q", len(program.vs), len(program.fs), program.vsEntry, program.fsEntry)
	}
	if n, ok := uniformBlockBytes(program.fs, 1); !ok || n != 16 {
		t.Errorf("the fragment module reads %d bytes of constants, known %t, want 16", n, ok)
	}
	if n, ok := uniformBlockBytes(program.fs, 0); !ok || n != 0 {
		t.Errorf("the fragment module reads %d bytes of the set of the vertex stage", n)
	}
	command := strings.Fields(os.Getenv("GGFX_SPIRV_VAL"))
	if len(command) == 0 {
		path, err := exec.LookPath("spirv-val")
		if err != nil {
			t.Skip("no spirv-val in PATH, and GGFX_SPIRV_VAL is not set")
		}
		command = []string{path}
	}
	validate := func(words []uint32) ([]byte, error) {
		module := make([]byte, 0, 4*len(words))
		for _, w := range words {
			module = binary.LittleEndian.AppendUint32(module, w)
		}
		cmd := exec.Command(command[0], append(command[1:], "--target-env", "vulkan1.3")...)
		cmd.Stdin = bytes.NewReader(module)
		return cmd.CombinedOutput()
	}
	// The validator must refuse a module, or the test proves nothing.
	if out, err := validate(program.fs[:len(program.fs)-1]); err == nil {
		t.Fatalf("spirv-val accepts a module that is not valid:\n%s", out)
	}
	for name, words := range map[string][]uint32{"vertex": program.vs, "fragment": program.fs} {
		if out, err := validate(words); err != nil {
			t.Errorf("spirv-val refuses the %s module of a texture copy: %v\n%s", name, err, out)
		}
	}
}

// TestDeviceValidationRuns checks that the device of the tests runs the validation layer: a wrong
// command through its device is an error in its log.
func TestDeviceValidationRuns(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	if !d.inst.validation {
		unavailable(t, "the test needs %s", validationLayerName)
	}
	if d.inst.log == nil {
		t.Fatal("the instance of the device has no validation log")
	}
	f.must(d.commands())
	d.dev.cmdSetViewport(d.cb, &vkViewport{width: 0, height: 1, maxDepth: 1})
	if _, n := d.inst.log.takeErrors(); n == 0 {
		t.Error("the validation layer reported nothing for a viewport of the width 0")
	}
}
