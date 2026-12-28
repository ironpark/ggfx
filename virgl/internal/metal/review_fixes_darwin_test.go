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

package metal

import (
	"crypto/sha256"
	"errors"
	"image"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestQuarantineSerializesConcurrentLinksAcrossDevices verifies B1: when two devices have both
// compiled functions for the same shader text concurrently and the first hits a compiler service
// failure during link, the second is rejected before invoking the linker again.
func TestQuarantineSerializesConcurrentLinksAcrossDevices(t *testing.T) {
	d1, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal d1: %v", err)
	}
	defer d1.Close()
	d2, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal d2: %v", err)
	}
	defer d2.Close()

	// Unique valid MSL so it never collides with other tests in the process-wide quarantine.
	const src = `
#include <metal_stdlib>
using namespace metal;
vertex float4 q_vs(uint id [[vertex_id]]) {
	return float4(float(id), 0.0, 0.0, 1.0); // B1 concurrent quarantine test
}
fragment float4 q_fs() {
	return float4(0.25, 0.5, 0.75, 1.0); // B1 concurrent quarantine test
}
`
	key := textKey(sha256.Sum256([]byte(src)))
	t.Cleanup(func() {
		quarantine.mu.Lock()
		delete(quarantine.texts, key)
		quarantine.full = false
		quarantine.mu.Unlock()
	})

	// Pre-populate both devices' library caches so both reach linkQuarantined with valid functions.
	var calls atomic.Int32
	entered := make(chan struct{})
	releaseFirst := make(chan struct{})

	d1.linkPipeline = func(_ mtlDevice, _ *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, []mtlBinding, []mtlBinding, *mtlError) {
		calls.Add(1)
		close(entered)
		<-releaseFirst
		return mtlRenderPipelineState{}, nil, nil, &mtlError{
			domain:  mtlLibraryErrorDomain,
			code:    mtlLibraryErrorInternal,
			message: "Compiler encountered XPC_ERROR_CONNECTION_INTERRUPTED",
		}
	}
	d2.linkPipeline = func(_ mtlDevice, _ *mtlRenderPipelineDescriptor) (mtlRenderPipelineState, []mtlBinding, []mtlBinding, *mtlError) {
		calls.Add(1)
		return mtlRenderPipelineState{}, nil, nil, nil
	}

	desc := gpu3d.PipelineDesc{
		VertexSource:   src,
		FragmentSource: src,
		VertexEntry:    "q_vs",
		FragmentEntry:  "q_fs",
		Blend:          gpu3d.Blend{WriteMask: 0xf},
		TargetFormat:   gpu3d.FormatRGBA8,
	}

	var wg sync.WaitGroup
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = d1.NewPipeline(desc)
	}()
	<-entered
	go func() {
		defer wg.Done()
		_, err2 = d2.NewPipeline(desc)
	}()
	close(releaseFirst)
	wg.Wait()

	if !errors.Is(err1, gpu3d.ErrCompilerUnavailable) {
		t.Fatalf("d1.NewPipeline error = %v, want ErrCompilerUnavailable", err1)
	}
	if err2 == nil {
		t.Fatal("d2.NewPipeline succeeded after concurrent quarantine")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("linker called %d times across both devices, want 1", got)
	}
}

// TestBlitCopyCommitsAtBlitLimit verifies M1: repeated same-format blit copies without Read advance
// d.serial at maxCommandBlits while preserving final pixel order.
func TestBlitCopyCommitsAtBlitLimit(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal: %v", err)
	}
	defer d.Close()

	desc := gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled}
	src, err := d.NewTexture(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := d.NewTexture(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	if err := src.Clear([4]float32{1, 0, 0, 1}); err != nil {
		t.Fatal(err)
	}
	if err := dst.Clear([4]float32{0, 1, 0, 1}); err != nil {
		t.Fatal(err)
	}
	// Resolve initial clears once so the loop exercises pure same-format blit reuse.
	if err := d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 4, 4)}); err != nil {
		t.Fatal(err)
	}
	startSerial := d.serial
	for range maxCommandBlits + 5 {
		if err := d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 4, 4)}); err != nil {
			t.Fatal(err)
		}
	}
	if d.serial <= startSerial {
		t.Fatalf("serial did not advance after %d blit copies (start=%d, got=%d)", maxCommandBlits+5, startSerial, d.serial)
	}
	// Final overwrite with blue verifies command ordering across the automatic commit boundary.
	if err := src.Clear([4]float32{0, 0, 1, 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 4, 4)}); err != nil {
		t.Fatal(err)
	}
	got, err := dst.Read(image.Rect(0, 0, 1, 1), 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0, 0, 255, 255}
	if string(got) != string(want) {
		t.Fatalf("dst pixel = %v, want %v", got, want)
	}
}

// TestInflightBytesBudgetAndLargeBufferInPlaceUpdate verifies M2: inflightBytes tracks pending bytes
// across commits until retirement, and updating a large in-use buffer (>maxPendingBytes) waits and
// updates in place rather than doubling peak memory.
func TestInflightBytesBudgetAndLargeBufferInPlaceUpdate(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal: %v", err)
	}
	defer d.Close()

	// Allocate a buffer larger than maxPendingBytes (65 MiB) and simulate it being referenced by
	// the current command buffer.
	const bigSize = maxPendingBytes + (1 << 20)
	buf, err := d.NewBuffer(gpu3d.BufferDesc{Size: bigSize, Usage: gpu3d.UsageVertex})
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	bm := buf.(*bufferMetal)
	origID := bm.buf.id

	// Simulate an uncommitted draw referencing this buffer.
	bm.used = d.serial
	if _, err := d.commands(); err != nil {
		t.Fatal(err)
	}
	if err := buf.Update(0, []byte{1, 2, 3, 4}); err != nil {
		t.Fatalf("large in-use Update: %v", err)
	}
	if bm.buf.id != origID {
		t.Fatal("large in-use buffer was replaced instead of waiting and updating in place")
	}
	if d.inflightBytes != 0 {
		t.Fatalf("inflightBytes = %d after waiting, want 0", d.inflightBytes)
	}
	if got := bm.buf.bytes()[:4]; got[0] != 1 || got[1] != 2 || got[2] != 3 || got[3] != 4 {
		t.Fatalf("updated bytes = %v, want [1 2 3 4]", got)
	}
}

// TestFailedFullUpdateAndDrawCopyPreserveClear verifies M3: when staging allocation fails during a
// full-texture Update, or constant-ring allocation fails during a full-texture drawCopy, the
// previously queued Clear color on the destination texture is preserved.
func TestFailedFullUpdateAndDrawCopyPreserveClear(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal: %v", err)
	}
	defer d.Close()

	desc := gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled}
	dst, err := d.NewTexture(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	src, err := d.NewTexture(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.Clear([4]float32{0, 0, 1, 1}); err != nil {
		t.Fatal(err)
	}

	// Queue a green clear on dst, then fail full Update staging allocation.
	if err := dst.Clear([4]float32{0, 1, 0, 1}); err != nil {
		t.Fatal(err)
	}
	d.allocShared = func(n int) (mtlBuffer, []byte, error) {
		return mtlBuffer{}, nil, errors.New("injected staging OOM")
	}
	err = dst.Update(image.Rect(0, 0, 4, 4), make([]byte, 4*4*4), 4*4)
	d.allocShared = nil
	if err == nil {
		t.Fatal("full Update succeeded despite injected staging OOM")
	}
	got, err := dst.Read(image.Rect(0, 0, 1, 1), 4)
	if err != nil {
		t.Fatal(err)
	}
	wantGreen := []byte{0, 255, 0, 255}
	if string(got) != string(wantGreen) {
		t.Fatalf("after failed full Update, dst pixel = %v, want %v", got, wantGreen)
	}

	// Queue a red clear on dst, force ring chunk allocation to fail during full drawCopy (FlipY).
	if err := dst.Clear([4]float32{1, 0, 0, 1}); err != nil {
		t.Fatal(err)
	}
	d.ring.release()
	d.ring.alloc = func(n int) (mtlBuffer, []byte, error) {
		return mtlBuffer{}, nil, errors.New("injected ring OOM")
	}
	err = d.CopyTexture(gpu3d.TextureCopy{Src: src, Dst: dst, SrcRect: image.Rect(0, 0, 4, 4), FlipY: true})
	d.ring.alloc = nil
	if err == nil {
		t.Fatal("full drawCopy succeeded despite injected ring OOM")
	}
	got, err = dst.Read(image.Rect(0, 0, 1, 1), 4)
	if err != nil {
		t.Fatal(err)
	}
	wantRed := []byte{255, 0, 0, 255}
	if string(got) != string(wantRed) {
		t.Fatalf("after failed full drawCopy, dst pixel = %v, want %v", got, wantRed)
	}
}

// TestNilLibraryNilErrorIsCompilerUnavailable verifies m1: the error produced when Metal returns
// both no library and no NSError classifies as ErrCompilerUnavailable and is retried without
// poisoning failureRecord.
func TestNilLibraryNilErrorIsCompilerUnavailable(t *testing.T) {
	d, err := NewDeviceMetal()
	if err != nil {
		t.Fatalf("NewDeviceMetal: %v", err)
	}
	defer d.Close()

	calls := 0
	d.compile = func(_ mtlDevice, _ string) (mtlLibrary, *mtlError) {
		calls++
		return mtlLibrary{}, &mtlError{
			domain:  mtlLibraryErrorDomain,
			code:    mtlLibraryErrorInternal,
			message: "the compiler returned no library and no error",
		}
	}
	desc := gpu3d.PipelineDesc{
		VertexSource:   "vertex void v() {}",
		FragmentSource: "fragment void f() {}",
		VertexEntry:    "v",
		FragmentEntry:  "f",
		Blend:          gpu3d.Blend{WriteMask: 0xf},
		TargetFormat:   gpu3d.FormatRGBA8,
	}
	for i := range 2 {
		_, err := d.NewPipeline(desc)
		if !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			t.Fatalf("call %d: err = %v, want ErrCompilerUnavailable", i+1, err)
		}
	}
	if calls != 2 {
		t.Fatalf("compile called %d times, want 2 (failure must not be cached)", calls)
	}
}

// TestViewportRectFloat64Addition verifies m2: right and bottom edges are computed in float64 to
// match MTLViewport instead of rounding away a fractional half-pixel boundary in float32.
func TestViewportRectFloat64Addition(t *testing.T) {
	// In float32, 0.50000012 + 3.0 rounds to 3.5 (edge 3), whereas in float64 it is > 3.5 (edge 4).
	x := float32(0.5000001192092896)
	v := gpu3d.Viewport{X: x, Y: x, W: 3, H: 3, MinZ: 0, MaxZ: 1}
	got := viewportRect(v)
	want := image.Rect(1, 1, 4, 4)
	if got != want {
		t.Fatalf("viewportRect(%+v) = %v, want %v", v, got, want)
	}
	// Negative origin with fractional width/height.
	vNeg := gpu3d.Viewport{X: -0.25, Y: -0.75, W: 4.5, H: 4.5, MinZ: 0, MaxZ: 1}
	gotNeg := viewportRect(vNeg)
	wantNeg := image.Rect(0, -1, 4, 4)
	if gotNeg != wantNeg {
		t.Fatalf("viewportRect(%+v) = %v, want %v", vNeg, gotNeg, wantNeg)
	}
}
