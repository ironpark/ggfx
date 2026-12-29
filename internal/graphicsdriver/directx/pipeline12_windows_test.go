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
	state.srvKey.resources[0] = &dummyRes
	state.srvKey.formats[0] = graphicsdriver.PixelFormatRGBA8

	state.resetDescriptorBindings()
	if state.internalCBVValid || state.userCBVValid || state.srvValid {
		t.Fatalf("resetDescriptorBindings did not clear valid flags: b0=%v b1=%v srv=%v",
			state.internalCBVValid, state.userCBVValid, state.srvValid)
	}
	if state.srvKey != (srvTableKey{}) {
		t.Fatalf("resetDescriptorBindings did not clear cached SRV key")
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
	if !p.hasRoom(0, 512, true) {
		t.Fatal("hasRoom should be true when exactly one SRV table and uniform budget fit")
	}

	p.frames[0].descriptors = maxDescriptorsPerFrame - graphics.ShaderSrcImageCount + 1
	if p.hasRoom(0, 512, true) {
		t.Fatal("hasRoom should be false when fewer than ShaderSrcImageCount descriptors remain and needSRV is true")
	}
	if !p.hasRoom(0, 512, false) {
		t.Fatal("hasRoom should be true when SRV table is cached (needSRV == false) even at descriptor limit")
	}

	p.frames[0].lastInternalVersion = 1
	p.frames[0].lastInternalGPU = 0x1000
	p.frames[0].lastUserVersion = 2
	p.frames[0].lastUserGPU = 0x2000
	p.frames[0].zeroUserGPU = 0x3000

	p.resetFrame(0, false)
	if !p.hasRoom(0, 512, true) {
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
	if !p.hasRoom(0, 512, true) {
		t.Fatal("hasRoom should be true when exact remaining ring bytes fit")
	}
	if p.hasRoom(0, 768, true) {
		t.Fatal("hasRoom should be false when growth would exceed maxUniformRingBytes")
	}
	if !p.hasRoom(0, 0, true) {
		t.Fatal("hasRoom should be true when draw reuses cached uniforms (needUniformBytes == 0)")
	}

	// Safe subtraction when offset is near MaxUint64 (must never wrap around).
	f.size = math.MaxUint64
	f.offset = math.MaxUint64 - 256
	if p.hasRoom(0, 512, true) {
		t.Fatal("hasRoom must reject near-MaxUint64 overflow")
	}

	// Oversized single draw (> maxUniformRingBytes): rejected while slot has live data,
	// allowed once the slot is drained empty (offset == 0 && retiredBytes == 0).
	oversized := uint64(maxUniformRingBytes + 4096)
	*f = frameUniforms12{size: minUniformRingSize, offset: 512}
	if p.hasRoom(0, oversized, true) {
		t.Fatal("oversized draw must trigger drain when slot has live bytes")
	}
	*f = frameUniforms12{size: minUniformRingSize, offset: 0, retiredBytes: 0}
	if !p.hasRoom(0, oversized, true) {
		t.Fatal("oversized draw must be allowed once slot is drained empty")
	}
	// After an oversized draw ran, any subsequent draw must drain so the oversized buffer is freed.
	*f = frameUniforms12{size: oversized, offset: oversized}
	if p.hasRoom(0, 256, true) {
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
		if got := computeUnderlayGeometry(b, tc.clip, tc.visible).hostClip; got != tc.want {
			t.Errorf("%s: the host's clip = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// O3: Verify quadInputElementDescsForDX12 matches QuadInstance per-instance layout and that
// pipelineStateKey separates triangle PSOs from instanced-quad PSOs.
func TestQuadInputLayoutAndPipelineStateKey(t *testing.T) {
	if len(quadInputElementDescsForDX12) != 3 {
		t.Fatalf("len(quadInputElementDescsForDX12) = %d, want 3", len(quadInputElementDescsForDX12))
	}
	for i, d := range quadInputElementDescsForDX12 {
		if d.SemanticName != vertexAttributeSemanticName {
			t.Errorf("desc[%d].SemanticName mismatch", i)
		}
		if d.SemanticIndex != uint32(i) {
			t.Errorf("desc[%d].SemanticIndex = %d, want %d", i, d.SemanticIndex, i)
		}
		if d.Format != _DXGI_FORMAT_R32G32B32A32_FLOAT {
			t.Errorf("desc[%d].Format = %d, want R32G32B32A32_FLOAT", i, d.Format)
		}
		if d.InputSlot != 0 {
			t.Errorf("desc[%d].InputSlot = %d, want 0", i, d.InputSlot)
		}
		if d.AlignedByteOffset != _D3D12_APPEND_ALIGNED_ELEMENT {
			t.Errorf("desc[%d].AlignedByteOffset = %#x, want APPEND_ALIGNED_ELEMENT", i, d.AlignedByteOffset)
		}
		if d.InputSlotClass != _D3D12_INPUT_CLASSIFICATION_PER_INSTANCE_DATA {
			t.Errorf("desc[%d].InputSlotClass = %d, want PER_INSTANCE_DATA", i, d.InputSlotClass)
		}
		if d.InstanceDataStepRate != 1 {
			t.Errorf("desc[%d].InstanceDataStepRate = %d, want 1", i, d.InstanceDataStepRate)
		}
	}

	triPSO := &_ID3D12PipelineState{}
	quadPSO := &_ID3D12PipelineState{}
	triKey := pipelineStateKey{
		blend:          graphicsdriver.BlendSourceOver,
		rtvFormat:      _DXGI_FORMAT_R8G8B8A8_UNORM,
		dsvFormat:      _DXGI_FORMAT_UNKNOWN,
		instancedQuads: false,
	}
	quadKey := triKey
	quadKey.instancedQuads = true
	if triKey == quadKey {
		t.Fatal("pipelineStateKey failed to distinguish triangles vs instancedQuads")
	}

	sh := &shader12{
		pipelineStates: map[pipelineStateKey]*_ID3D12PipelineState{
			triKey:  triPSO,
			quadKey: quadPSO,
		},
	}
	gotTri, err := sh.pipelineState(graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, _DXGI_FORMAT_R8G8B8A8_UNORM, _DXGI_FORMAT_UNKNOWN, false)
	if err != nil || gotTri != triPSO {
		t.Fatalf("triangle pipelineState = (%p, %v), want (%p, nil)", gotTri, err, triPSO)
	}
	gotQuad, err := sh.pipelineState(graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, _DXGI_FORMAT_R8G8B8A8_UNORM, _DXGI_FORMAT_UNKNOWN, true)
	if err != nil || gotQuad != quadPSO {
		t.Fatalf("quad pipelineState = (%p, %v), want (%p, nil)", gotQuad, err, quadPSO)
	}
}

// O1: Per-frame SRV descriptor table cache reuses GPU handles for repeated source-texture tuples
// without consuming extra descriptors or calling CreateShaderResourceView again, sustains >4096
// alternating draws without exhausting the heap, distinguishes formats, and clears on resetFrame.
func TestPipelineStatesSRVCache(t *testing.T) {
	fake := newFakeD3D12(t)
	device := &_ID3D12Device{vtbl: &fakeDeviceVtbl}
	cmdList := &_ID3D12GraphicsCommandList{vtbl: &fakeListVtbl}
	fake.listOpen = true

	const descSize = 32
	var p pipelineStates
	p.rootSignature = &_ID3D12RootSignature{}
	p.shaderDescriptorHeap = &_ID3D12DescriptorHeap{vtbl: &fakeHeapVtbl}
	p.shaderDescriptorSize = descSize
	p.shaderDescriptorCPUStart = _D3D12_CPU_DESCRIPTOR_HANDLE{ptr: 0x10000}
	p.shaderDescriptorGPUStart = _D3D12_GPU_DESCRIPTOR_HANDLE{ptr: 0x20000}

	// Pre-populate a backing uniform buffer so prepareDraw writes into real Go memory.
	uniformBacking := make([]byte, minUniformRingSize)
	p.frames[0] = frameUniforms12{
		buffer:     &_ID3D12Resource{vtbl: &fakeResourceVtbl},
		gpuAddress: 0x80000000,
		data:       unsafe.Pointer(&uniformBacking[0]),
		size:       uint64(len(uniformBacking)),
	}

	pso := &_ID3D12PipelineState{}
	sh := &shader12{
		pipelineStates: map[pipelineStateKey]*_ID3D12PipelineState{
			{
				blend:     graphicsdriver.BlendCopy,
				rtvFormat: _DXGI_FORMAT_R8G8B8A8_UNORM,
				dsvFormat: _DXGI_FORMAT_UNKNOWN,
			}: pso,
		},
	}

	makeImg := func(format graphicsdriver.PixelFormat) *image12 {
		return &image12{
			width:   16,
			height:  16,
			format:  format,
			texture: &_ID3D12Resource{vtbl: &fakeResourceVtbl},
		}
	}
	imgA := makeImg(graphicsdriver.PixelFormatRGBA8)
	imgB := makeImg(graphicsdriver.PixelFormatRGBA8)
	imgC := makeImg(graphicsdriver.PixelFormatA8)
	imgD := makeImg(graphicsdriver.PixelFormatRGBA8)

	tuples := [][graphics.ShaderSrcImageCount]*image12{
		{imgA},
		{imgB},
		{imgC},
		{imgA, imgD},
	}

	var listState drawListState12
	internal := make([]uint32, graphics.PreservedUniformDwordCount)
	versions := graphicsdriver.UniformVersions{Internal: 1}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}

	// First draw with each of the 4 distinct tuples populates the cache.
	wantHandles := make([]uint64, len(tuples))
	for idx, srcs := range tuples {
		key := makeSRVTableKey(srcs)
		if !p.needsSRVDescriptors(0, &listState, key) {
			t.Fatalf("tuple %d unexpectedly cached before first draw", idx)
		}
		if err := p.drawTriangles(device, cmdList, &listState, 0, _DXGI_FORMAT_R8G8B8A8_UNORM, _DXGI_FORMAT_UNKNOWN, srcs, key, sh, regions, internal, nil, versions, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, 0); err != nil {
			t.Fatalf("drawTriangles tuple %d: %v", idx, err)
		}
		wantHandles[idx] = fake.boundSRVHandles[len(fake.boundSRVHandles)-1]
	}
	if got, want := p.frames[0].descriptors, len(tuples)*graphics.ShaderSrcImageCount; got != want {
		t.Fatalf("descriptors after 4 unique tuples = %d, want %d", got, want)
	}
	if got, want := fake.srvCreated, len(tuples)*graphics.ShaderSrcImageCount; got != want {
		t.Fatalf("CreateShaderResourceView calls = %d, want %d", got, want)
	}

	// Alternate across the 4 cached tuples more than maxDrawsPerFrame times:
	// ZERO new descriptors, ZERO new CreateShaderResourceView calls, exact GPU handle reuse.
	const alternatingDraws = maxDrawsPerFrame + 512
	for i := range alternatingDraws {
		idx := i % len(tuples)
		srcs := tuples[idx]
		key := makeSRVTableKey(srcs)
		if p.needsSRVDescriptors(0, &listState, key) {
			t.Fatalf("draw %d: cached tuple %d reported needsSRVDescriptors=true", i, idx)
		}
		if !p.hasRoom(0, 0, false) {
			t.Fatalf("draw %d: hasRoom returned false for cached SRV & cached uniforms", i)
		}
		if err := p.drawTriangles(device, cmdList, &listState, 0, _DXGI_FORMAT_R8G8B8A8_UNORM, _DXGI_FORMAT_UNKNOWN, srcs, key, sh, regions, internal, nil, versions, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, 0); err != nil {
			t.Fatalf("draw %d: %v", i, err)
		}
		gotHandle := fake.boundSRVHandles[len(fake.boundSRVHandles)-1]
		if gotHandle != wantHandles[idx] {
			t.Fatalf("draw %d tuple %d: bound GPU handle %#x, want cached %#x", i, idx, gotHandle, wantHandles[idx])
		}
	}
	if got, want := p.frames[0].descriptors, len(tuples)*graphics.ShaderSrcImageCount; got != want {
		t.Fatalf("descriptors grew during cached alternating draws: got %d, want %d", got, want)
	}
	if got, want := fake.srvCreated, len(tuples)*graphics.ShaderSrcImageCount; got != want {
		t.Fatalf("CreateShaderResourceView called during cached draws: got %d, want %d", got, want)
	}

	// Same resource pointer with different pixel format must miss the cache.
	imgAAsA8 := &image12{width: 16, height: 16, format: graphicsdriver.PixelFormatA8, texture: imgA.texture}
	altSrcs := [graphics.ShaderSrcImageCount]*image12{imgAAsA8}
	altKey := makeSRVTableKey(altSrcs)
	if !p.needsSRVDescriptors(0, &listState, altKey) {
		t.Fatal("same resource with different PixelFormat must not alias srvCache entry")
	}

	// resetFrame clears srvCache and descriptors so subsequent draws re-populate from offset 0.
	p.resetFrame(0, false)
	listState = drawListState12{}
	if len(p.frames[0].srvCache) != 0 || p.frames[0].descriptors != 0 {
		t.Fatalf("resetFrame did not clear srvCache (%d) or descriptors (%d)", len(p.frames[0].srvCache), p.frames[0].descriptors)
	}
	if !p.needsSRVDescriptors(0, &listState, makeSRVTableKey(tuples[0])) {
		t.Fatal("tuple 0 should need descriptors again after resetFrame")
	}
}

// O6: Pooled CPU-only descriptor heap grows in 256-slot chunks, reuses freed slots without extra
// COM heaps or GetCPUDescriptorHandleForHeapStart calls, and releases every chunk on release().
func TestDescriptorPool12ChunkGrowthAndReuse(t *testing.T) {
	fake := newFakeD3D12(t)
	device := &_ID3D12Device{vtbl: &fakeDeviceVtbl}

	const descSize = 32
	var pool descriptorPool12
	pool.init(_D3D12_DESCRIPTOR_HEAP_TYPE_RTV, descSize)

	const totalAllocs = descriptorPoolChunkSize + 10
	seenHandles := make(map[uintptr]int, totalAllocs)
	slots := make([]int, totalAllocs)
	handles := make([]_D3D12_CPU_DESCRIPTOR_HANDLE, totalAllocs)

	for i := range totalAllocs {
		slot, h, err := pool.alloc(device)
		if err != nil {
			t.Fatalf("alloc %d: %v", i, err)
		}
		if slot != i {
			t.Fatalf("alloc %d: slot = %d, want %d", i, slot, i)
		}
		if prev, dup := seenHandles[h.ptr]; dup {
			t.Fatalf("alloc %d duplicated handle %#x from slot %d", i, h.ptr, prev)
		}
		seenHandles[h.ptr] = slot
		slots[i] = slot
		handles[i] = h
	}

	if fake.heapsCreated != 2 {
		t.Fatalf("heapsCreated = %d, want 2 chunks for %d allocs", fake.heapsCreated, totalAllocs)
	}
	if fake.heapStartCalls != 2 {
		t.Fatalf("GetCPUDescriptorHandleForHeapStart called %d times, want 2 (once per chunk)", fake.heapStartCalls)
	}

	// Free three slots across both chunks and confirm LIFO reuse with zero new heaps/calls.
	freed := []int{5, 100, descriptorPoolChunkSize + 4}
	for _, s := range freed {
		pool.freeSlot(s)
	}
	for i := len(freed) - 1; i >= 0; i-- {
		wantSlot := freed[i]
		gotSlot, gotHandle, err := pool.alloc(device)
		if err != nil {
			t.Fatalf("re-alloc %d: %v", wantSlot, err)
		}
		if gotSlot != wantSlot || gotHandle != handles[wantSlot] {
			t.Fatalf("re-alloc got (%d, %#x), want (%d, %#x)", gotSlot, gotHandle.ptr, wantSlot, handles[wantSlot].ptr)
		}
	}
	if fake.heapsCreated != 2 || fake.heapStartCalls != 2 {
		t.Fatalf("reuse unexpectedly created heaps (%d) or queried heap starts (%d)", fake.heapsCreated, fake.heapStartCalls)
	}

	pool.release()
	if fake.heapsReleased != 2 {
		t.Fatalf("heapsReleased = %d, want 2", fake.heapsReleased)
	}
	if len(pool.heaps) != 0 || pool.nextIndex != 0 || len(pool.free) != 0 {
		t.Fatalf("pool not cleared after release: heaps=%d next=%d free=%d", len(pool.heaps), pool.nextIndex, len(pool.free))
	}
	// Post-release freeSlot must be a safe no-op.
	pool.freeSlot(0)
	if len(pool.free) != 0 {
		t.Fatalf("post-release freeSlot appended to free list")
	}
}
