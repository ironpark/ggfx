// Copyright 2026 The Ebitengine Authors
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

package directx

import (
	"encoding/binary"
	"image"
	"math"
	"runtime"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

func TestD3D12RootParameterLayout(t *testing.T) {
	var p _D3D12_ROOT_PARAMETER

	var (
		wantSize           uintptr
		wantAlign          uintptr
		wantUnionOffset    uintptr
		wantUnionSize      uintptr
		wantVisibilityOff  uintptr
		wantTableSize      uintptr
		wantTablePtrOffset uintptr
	)
	if is64bit {
		wantSize = 32
		wantAlign = 8
		wantUnionOffset = 8
		wantUnionSize = 16
		wantVisibilityOff = 24
		wantTableSize = 16
		wantTablePtrOffset = 8
	} else {
		wantSize = 20
		wantAlign = 4
		wantUnionOffset = 4
		wantUnionSize = 12 // 8B DescriptorTable/Descriptor + 4B padding for 12B Constants
		wantVisibilityOff = 16
		wantTableSize = 8
		wantTablePtrOffset = 4
	}

	if got := unsafe.Sizeof(p); got != wantSize {
		t.Fatalf("sizeof(_D3D12_ROOT_PARAMETER) = %d, want %d", got, wantSize)
	}
	if got := unsafe.Alignof(p); got != wantAlign {
		t.Fatalf("alignof(_D3D12_ROOT_PARAMETER) = %d, want %d", got, wantAlign)
	}
	if got := unsafe.Offsetof(p.ParameterType); got != 0 {
		t.Fatalf("offsetof(ParameterType) = %d, want 0", got)
	}
	if got := unsafe.Offsetof(p.union); got != wantUnionOffset {
		t.Fatalf("offsetof(union) = %d, want %d", got, wantUnionOffset)
	}
	if got := unsafe.Sizeof(p.union); got != wantUnionSize {
		t.Fatalf("sizeof(union) = %d, want %d", got, wantUnionSize)
	}
	if got := unsafe.Offsetof(p.ShaderVisibility); got != wantVisibilityOff {
		t.Fatalf("offsetof(ShaderVisibility) = %d, want %d", got, wantVisibilityOff)
	}
	if got := unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR{}); got != 8 {
		t.Fatalf("sizeof(_D3D12_ROOT_DESCRIPTOR) = %d, want 8", got)
	}
	if got := unsafe.Sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE{}); got != wantTableSize {
		t.Fatalf("sizeof(_D3D12_ROOT_DESCRIPTOR_TABLE) = %d, want %d", got, wantTableSize)
	}
	if got := unsafe.Offsetof(_D3D12_ROOT_DESCRIPTOR_TABLE{}.pDescriptorRanges); got != wantTablePtrOffset {
		t.Fatalf("offsetof(pDescriptorRanges) = %d, want %d", got, wantTablePtrOffset)
	}

	// Verify byte-level encoding of DescriptorTable and Descriptor union variants, including
	// clearing stale bytes when switching variants. Pin rng so its address stays fixed while held
	// inside the opaque byte union.
	rng := _D3D12_DESCRIPTOR_RANGE{
		RangeType:          _D3D12_DESCRIPTOR_RANGE_TYPE_SRV,
		NumDescriptors:     graphics.ShaderSrcImageCount,
		BaseShaderRegister: 0,
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&rng)
	p.ParameterType = _D3D12_ROOT_PARAMETER_TYPE_DESCRIPTOR_TABLE
	p.ShaderVisibility = _D3D12_SHADER_VISIBILITY_PIXEL
	p.setDescriptorTable(_D3D12_ROOT_DESCRIPTOR_TABLE{
		NumDescriptorRanges: 3,
		pDescriptorRanges:   &rng,
	})

	raw := unsafe.Slice((*byte)(unsafe.Pointer(&p)), unsafe.Sizeof(p))
	if got := binary.LittleEndian.Uint32(raw[wantUnionOffset : wantUnionOffset+4]); got != 3 {
		t.Fatalf("table NumDescriptorRanges bytes = %d, want 3", got)
	}
	wantPtr := uintptr(unsafe.Pointer(&rng))
	ptrOff := wantUnionOffset + wantTablePtrOffset
	var gotPtr uintptr
	if is64bit {
		gotPtr = uintptr(binary.LittleEndian.Uint64(raw[ptrOff : ptrOff+8]))
	} else {
		gotPtr = uintptr(binary.LittleEndian.Uint32(raw[ptrOff : ptrOff+4]))
	}
	if gotPtr != wantPtr {
		t.Fatalf("table pDescriptorRanges bytes = %#x, want %#x", gotPtr, wantPtr)
	}
	if num, ptr := p.descriptorTableRaw(); num != 3 || ptr != wantPtr {
		t.Fatalf("descriptorTableRaw() = (%d, %#x), want (3, %#x)", num, ptr, wantPtr)
	}

	// Overwrite the same struct with a root descriptor and ensure trailing union bytes are zeroed.
	p.ParameterType = _D3D12_ROOT_PARAMETER_TYPE_CBV
	p.ShaderVisibility = _D3D12_SHADER_VISIBILITY_ALL
	p.setDescriptor(_D3D12_ROOT_DESCRIPTOR{
		ShaderRegister: 0x11223344,
		RegisterSpace:  0x55667788,
	})
	if got := binary.LittleEndian.Uint32(raw[wantUnionOffset : wantUnionOffset+4]); got != 0x11223344 {
		t.Fatalf("descriptor ShaderRegister bytes = %#x, want 0x11223344", got)
	}
	if got := binary.LittleEndian.Uint32(raw[wantUnionOffset+4 : wantUnionOffset+8]); got != 0x55667788 {
		t.Fatalf("descriptor RegisterSpace bytes = %#x, want 0x55667788", got)
	}
	for off := wantUnionOffset + 8; off < wantUnionOffset+wantUnionSize; off++ {
		if raw[off] != 0 {
			t.Fatalf("trailing union byte at offset %d = %#x, want 0", off, raw[off])
		}
	}
	if desc := p.descriptor(); desc.ShaderRegister != 0x11223344 || desc.RegisterSpace != 0x55667788 {
		t.Fatalf("descriptor() = %+v, want {ShaderRegister:0x11223344 RegisterSpace:0x55667788}", desc)
	}
}

func TestBuildRootParameters(t *testing.T) {
	if rootParamInternalCBV != 0 || rootParamUserCBV != 1 || rootParamSRVTable != 2 {
		t.Fatalf("unexpected root parameter indices: b0=%d, b1=%d, srv=%d", rootParamInternalCBV, rootParamUserCBV, rootParamSRVTable)
	}

	srv := _D3D12_DESCRIPTOR_RANGE{
		RangeType:          _D3D12_DESCRIPTOR_RANGE_TYPE_SRV,
		NumDescriptors:     graphics.ShaderSrcImageCount,
		BaseShaderRegister: 0,
		RegisterSpace:      0,
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&srv)
	params := buildRootParameters(&srv)

	// Root parameter 0: b0 internal CBV, VISIBILITY_ALL.
	p0 := params[rootParamInternalCBV]
	if p0.ParameterType != _D3D12_ROOT_PARAMETER_TYPE_CBV {
		t.Errorf("param 0 ParameterType = %d, want CBV", p0.ParameterType)
	}
	if p0.ShaderVisibility != _D3D12_SHADER_VISIBILITY_ALL {
		t.Errorf("param 0 ShaderVisibility = %d, want ALL", p0.ShaderVisibility)
	}
	if d := p0.descriptor(); d.ShaderRegister != 0 || d.RegisterSpace != 0 {
		t.Errorf("param 0 descriptor = %+v, want b0 space0", d)
	}

	// Root parameter 1: b1 user CBV, VISIBILITY_ALL (3D vertex shaders also read b1).
	p1 := params[rootParamUserCBV]
	if p1.ParameterType != _D3D12_ROOT_PARAMETER_TYPE_CBV {
		t.Errorf("param 1 ParameterType = %d, want CBV", p1.ParameterType)
	}
	if p1.ShaderVisibility != _D3D12_SHADER_VISIBILITY_ALL {
		t.Errorf("param 1 ShaderVisibility = %d, want ALL (3D VS reads b1)", p1.ShaderVisibility)
	}
	if d := p1.descriptor(); d.ShaderRegister != 1 || d.RegisterSpace != 0 {
		t.Errorf("param 1 descriptor = %+v, want b1 space0", d)
	}

	// Root parameter 2: SRV table t0..t3, VISIBILITY_PIXEL.
	p2 := params[rootParamSRVTable]
	if p2.ParameterType != _D3D12_ROOT_PARAMETER_TYPE_DESCRIPTOR_TABLE {
		t.Errorf("param 2 ParameterType = %d, want DESCRIPTOR_TABLE", p2.ParameterType)
	}
	if p2.ShaderVisibility != _D3D12_SHADER_VISIBILITY_PIXEL {
		t.Errorf("param 2 ShaderVisibility = %d, want PIXEL", p2.ShaderVisibility)
	}
	if num, ptr := p2.descriptorTableRaw(); num != 1 || ptr != uintptr(unsafe.Pointer(&srv)) {
		t.Errorf("param 2 table = (%d, %#x), want (1, %#x)", num, ptr, uintptr(unsafe.Pointer(&srv)))
	}
}

func TestDrawListState12RootCBVCache(t *testing.T) {
	var state drawListState12

	// First draw binds both b0 and b1.
	if !state.bindInternalCBV(0x1000) {
		t.Fatal("initial bindInternalCBV should report dirty")
	}
	if !state.bindUserCBV(0x2000) {
		t.Fatal("initial bindUserCBV should report dirty")
	}

	// Same addresses skip both binds.
	if state.bindInternalCBV(0x1000) {
		t.Fatal("unchanged b0 should be cached")
	}
	if state.bindUserCBV(0x2000) {
		t.Fatal("unchanged b1 should be cached")
	}

	// Updating only b0 does not invalidate b1.
	if !state.bindInternalCBV(0x1100) {
		t.Fatal("changed b0 should report dirty")
	}
	if state.bindUserCBV(0x2000) {
		t.Fatal("b1 should remain cached when only b0 changed")
	}

	// Updating only b1 does not invalidate b0.
	if state.bindInternalCBV(0x1100) {
		t.Fatal("b0 should remain cached when only b1 changed")
	}
	if !state.bindUserCBV(0x2100) {
		t.Fatal("changed b1 should report dirty")
	}

	// Simulate an active SRV binding and verify resetDescriptorBindings invalidates b0, b1, and SRV.
	var dummyRes _ID3D12Resource
	state.srvValid = true
	state.srvResources[0] = &dummyRes
	state.srvFormats[0] = graphicsdriver.PixelFormatRGBA8

	state.resetDescriptorBindings()
	if state.internalCBVValid || state.userCBVValid || state.srvValid {
		t.Fatalf("resetDescriptorBindings did not clear valid flags: b0=%v b1=%v srv=%v",
			state.internalCBVValid, state.userCBVValid, state.srvValid)
	}
	if state.srvResources[0] != nil || state.srvFormats[0] != 0 {
		t.Fatalf("resetDescriptorBindings did not clear cached SRV arrays")
	}
	if !state.bindInternalCBV(0x1100) {
		t.Fatal("b0 must rebind after resetDescriptorBindings even for same address")
	}
	if !state.bindUserCBV(0x2100) {
		t.Fatal("b1 must rebind after resetDescriptorBindings even for same address")
	}

	// Command list Reset clears drawListState12 via zero-value assignment.
	state.invariantsSet = true
	state.scissorValid = true
	state.srvValid = true
	state = drawListState12{}
	if state.invariantsSet || state.internalCBVValid || state.userCBVValid || state.srvValid || state.scissorValid {
		t.Fatal("zero-value drawListState12 must invalidate all cached bindings")
	}
	if !state.bindInternalCBV(0x1100) || !state.bindUserCBV(0x2100) {
		t.Fatal("both root CBVs must rebind after command list reset")
	}
}

func TestConstantBufferAlignmentAndZeroInit(t *testing.T) {
	// Shaders with 0-byte user uniforms must still allocate a 256B slice so b1 is never null.
	for _, tc := range []struct {
		in   uint32
		want uint64
	}{
		{0, 256},
		{1, 256},
		{16, 256},
		{256, 256},
		{257, 512},
		{512, 512},
		{math.MaxUint32, uint64(math.MaxUint32) + 1},
	} {
		if got := userConstantBufferAlignedSize(tc.in); got != tc.want {
			t.Errorf("userConstantBufferAlignedSize(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	// Reused ring slices may contain stale data from an earlier frame; writeConstantBuffer must
	// zero all unused dwords for both empty and partial user uniform blocks.
	buf := make([]uint32, constantBufferAlignment/4)
	for i := range buf {
		buf[i] = 0xdeadbeef
	}
	writeConstantBuffer(buf, nil)
	for i, v := range buf {
		if v != 0 {
			t.Fatalf("empty writeConstantBuffer left stale dword at [%d] = %#x", i, v)
		}
	}

	for i := range buf {
		buf[i] = 0xfeedface
	}
	src := []uint32{10, 20, 30, 40}
	writeConstantBuffer(buf, src)
	for i, want := range src {
		if buf[i] != want {
			t.Fatalf("partial writeConstantBuffer[%d] = %d, want %d", i, buf[i], want)
		}
	}
	for i := len(src); i < len(buf); i++ {
		if buf[i] != 0 {
			t.Fatalf("partial writeConstantBuffer left stale tail at [%d] = %#x", i, buf[i])
		}
	}
}

func TestPipelineStatesDescriptorBudgetAndReset(t *testing.T) {
	if maxDescriptorsPerFrame != maxDrawsPerFrame*graphics.ShaderSrcImageCount {
		t.Fatalf("maxDescriptorsPerFrame = %d, want %d (SRV-only)", maxDescriptorsPerFrame, maxDrawsPerFrame*graphics.ShaderSrcImageCount)
	}

	var p pipelineStates
	p.frames[0].descriptors = maxDescriptorsPerFrame - graphics.ShaderSrcImageCount
	if !p.hasRoom(0, 512) {
		t.Fatal("hasRoom should be true when exactly one SRV table and uniform budget fit")
	}

	p.frames[0].descriptors = maxDescriptorsPerFrame - graphics.ShaderSrcImageCount + 1
	if p.hasRoom(0, 512) {
		t.Fatal("hasRoom should be false when fewer than ShaderSrcImageCount descriptors remain")
	}

	p.frames[0].lastInternalVersion = 1
	p.frames[0].lastInternalGPU = 0x1000
	p.frames[0].lastUserVersion = 2
	p.frames[0].lastUserGPU = 0x2000
	p.frames[0].zeroUserGPU = 0x3000

	p.resetFrame(0, false)
	if !p.hasRoom(0, 512) {
		t.Fatal("hasRoom should be true after resetFrame")
	}
	f := &p.frames[0]
	if f.descriptors != 0 || f.lastInternalGPU != 0 || f.lastUserGPU != 0 || f.zeroUserGPU != 0 {
		t.Fatalf("resetFrame did not clear cached uniform ring state: %+v", *f)
	}
}

func TestUniformRingBudgetOverflowAndShrink(t *testing.T) {
	// Overflow-safe growth sizing.
	for _, tc := range []struct {
		cur, req, want uint64
	}{
		{0, 512, minUniformRingSize},
		{minUniformRingSize, 512, 2 * minUniformRingSize},
		{maxUniformRingBytes / 2, 512, maxUniformRingBytes},
		{maxUniformRingBytes, 512, maxUniformRingBytes},
		{math.MaxUint64, 512, maxUniformRingBytes},
		{1 << 63, 512, maxUniformRingBytes},
		{minUniformRingSize, maxUniformRingBytes + 256, maxUniformRingBytes + 256},
	} {
		if got := nextUniformRingSize(tc.cur, tc.req); got != tc.want {
			t.Errorf("nextUniformRingSize(%d, %d) = %d, want %d", tc.cur, tc.req, got, tc.want)
		}
	}

	var p pipelineStates
	f := &p.frames[0]

	// Ordinary full 16 MiB ring: fast path fits up to exact capacity, then forces drain.
	f.size = maxUniformRingBytes
	f.offset = maxUniformRingBytes - 512
	if !p.hasRoom(0, 512) {
		t.Fatal("hasRoom should be true when exact remaining ring bytes fit")
	}
	if p.hasRoom(0, 768) {
		t.Fatal("hasRoom should be false when growth would exceed maxUniformRingBytes")
	}
	if !p.hasRoom(0, 0) {
		t.Fatal("hasRoom should be true when draw reuses cached uniforms (needUniformBytes == 0)")
	}

	// Safe subtraction when offset is near MaxUint64 (must never wrap around).
	f.size = math.MaxUint64
	f.offset = math.MaxUint64 - 256
	if p.hasRoom(0, 512) {
		t.Fatal("hasRoom must reject near-MaxUint64 overflow")
	}

	// Oversized single draw (> maxUniformRingBytes): rejected while slot has live data,
	// allowed once the slot is drained empty (offset == 0 && retiredBytes == 0).
	oversized := uint64(maxUniformRingBytes + 4096)
	*f = frameUniforms12{size: minUniformRingSize, offset: 512}
	if p.hasRoom(0, oversized) {
		t.Fatal("oversized draw must trigger drain when slot has live bytes")
	}
	*f = frameUniforms12{size: minUniformRingSize, offset: 0, retiredBytes: 0}
	if !p.hasRoom(0, oversized) {
		t.Fatal("oversized draw must be allowed once slot is drained empty")
	}
	// After an oversized draw ran, any subsequent draw must drain so the oversized buffer is freed.
	*f = frameUniforms12{size: oversized, offset: oversized}
	if p.hasRoom(0, 256) {
		t.Fatal("follow-up draw after oversized buffer must trigger drain")
	}

	// Oversized buffers are released immediately on both mid-frame (use == nil) and frame-end resets.
	if !shouldReleaseUniformRing(oversized, oversized, nil) {
		t.Fatal("oversized buffer must be released even on mid-frame reset (use == nil)")
	}
	var peak recent.Peak
	if !shouldReleaseUniformRing(oversized, oversized, &peak) {
		t.Fatal("oversized buffer must be released on frame-end reset")
	}

	// Normal over-provisioned buffers stay warm within recent.Window and shrink after 2*Window small frames.
	var shrinkPeak recent.Peak
	const bigRing = 4 * 1024 * 1024
	if shouldReleaseUniformRing(bigRing, bigRing, &shrinkPeak) {
		t.Fatal("buffer matching current peak should not shrink")
	}
	for range recent.Window / 2 {
		recent.Advance()
		if shouldReleaseUniformRing(bigRing, 1024, &shrinkPeak) {
			t.Fatal("buffer should remain warm within recent.Window")
		}
	}
	recent.AdvanceBy(2 * recent.Window)
	if !shouldReleaseUniformRing(bigRing, 1024, &shrinkPeak) {
		t.Fatal("over-provisioned buffer should shrink after 2*recent.Window small frames")
	}
	if shouldReleaseUniformRing(minUniformRingSize, 256, &shrinkPeak) {
		t.Fatal("buffer at minUniformRingSize should never shrink further")
	}
}

func TestSwapChainShrinkRequest(t *testing.T) {
	// Plain HWND swap chains never reuse oversized buffers or use shrinkRequested.
	plain := &swapChain{bufferWidth: 2048, bufferHeight: 2048}
	plain.requestShrinkIfOversized(800, 600)
	if plain.shrinkRequested {
		t.Fatal("plain HWND swapChain should not set shrinkRequested")
	}
	if plain.canReuseBuffers(800, 600) {
		t.Fatal("plain HWND swapChain should not reuse buffers")
	}

	// DirectComposition swap chains reuse oversized buffers until Trim sets shrinkRequested.
	dcomp := &swapChain{
		tree:         &dcompTree{},
		bufferWidth:  3072,
		bufferHeight: 2048,
	}
	if !dcomp.canReuseBuffers(800, 600) {
		t.Fatal("DComp swapChain should reuse oversized buffers before Trim")
	}
	dcomp.requestShrinkIfOversized(3072, 2048)
	if dcomp.shrinkRequested {
		t.Fatal("DComp swapChain matching window size should not set shrinkRequested")
	}
	dcomp.requestShrinkIfOversized(800, 600)
	if !dcomp.shrinkRequested {
		t.Fatal("oversized DComp swapChain should set shrinkRequested")
	}
	if dcomp.canReuseBuffers(800, 600) {
		t.Fatal("DComp swapChain with shrinkRequested must not reuse oversized buffers")
	}

	// A host asking for the other alpha mode with SetOpaque reallocates the swap chain at the next
	// draw, even when its buffers would fit.
	dcomp.shrinkRequested = false
	if dcomp.reallocRequested() {
		t.Fatal("DComp swapChain in the requested alpha mode should not need reallocation")
	}
	host := compositionHost{tree: dcomp.tree}
	host.SetOpaque(false)
	if !dcomp.reallocRequested() || dcomp.canReuseBuffers(800, 600) {
		t.Fatal("DComp swapChain should be reallocated after SetOpaque(false)")
	}
	dcomp.transparent = true
	if dcomp.reallocRequested() {
		t.Fatal("DComp swapChain recreated with premultiplied alpha should not need reallocation")
	}
	host.SetOpaque(true)
	if !dcomp.reallocRequested() {
		t.Fatal("DComp swapChain should be reallocated after SetOpaque(true)")
	}
}

func TestUnderlayLocalClip(t *testing.T) {
	b := image.Rect(100, 50, 500, 350)
	for _, tc := range []struct {
		name    string
		clip    image.Rectangle
		visible bool
		want    _D2D_RECT_F
	}{
		{"no clip", image.Rectangle{}, true, _D2D_RECT_F{Right: 400, Bottom: 300}},
		{"hidden", image.Rectangle{}, false, _D2D_RECT_F{}},
		{"partial", image.Rect(0, 100, 300, 1000), true, _D2D_RECT_F{Left: 0, Top: 50, Right: 200, Bottom: 300}},
		{"outside", image.Rect(600, 0, 700, 100), true, _D2D_RECT_F{}},
	} {
		if got := underlayLocalClip(b, tc.clip, tc.visible); got != tc.want {
			t.Errorf("%s: underlayLocalClip = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
