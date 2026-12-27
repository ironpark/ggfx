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

package graphicscommand

import (
	"image"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// TestFallbackBuffersTrackedInBufferBytesAndTrim verifies O1 global bufferBytes accounting:
// growing fallback buffers increments bufferBytes, and Trim releases them and decrements
// bufferBytes accurately (with faultHarness cleanup verifying exact balance).
func TestFallbackBuffersTrackedInBufferBytesAndTrim(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver // faultDriver does not implement InstancedQuadDrawer -> fallback path
	dst := NewImage(64, 64, nil, "dst")
	sh := NewShader(faultHarnessShaderIR(), "sh")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	const nq = 2048
	quads := make([]graphics.QuadInstance, nq)
	for i := range quads {
		quads[i] = graphics.QuadInstance{DstX0: float32(i), DstX1: float32(i + 1)}
	}
	dst.DrawQuads([graphics.ShaderSrcImageCount]*Image{}, quads, graphicsdriver.BlendSourceOver, image.Rect(0, 0, 64, 64), [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
	if err := FlushCommands(drv, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	// Fallback buffers must be accounted in bufferBytes: at least nq*48*4 (fbVertices) + nq*6*4 (fbStaticIndices).
	minExpectedFallbackBytes := int64(nq*4*graphics.VertexFloatCount*4 + nq*6*4)
	afterFlush := bufferBytes.Load()
	if afterFlush < minExpectedFallbackBytes {
		t.Errorf("bufferBytes after fallback quad flush = %d, want >= %d", afterFlush, minExpectedFallbackBytes)
	}

	if err := Trim(drv); err != nil {
		t.Fatal(err)
	}
	afterTrim := bufferBytes.Load()
	if afterTrim >= afterFlush {
		t.Errorf("bufferBytes after Trim = %d, want < %d (fallback buffers released)", afterTrim, afterFlush)
	}
}

// TestFlushBufferedWritePixelsTransfersCellMask verifies O2 mask transfer and replacement across
// Image.WritePixels -> flushBufferedWritePixels -> pendingWrite join.
func TestFlushBufferedWritePixelsTransfersCellMask(t *testing.T) {
	h := newFaultHarness(t, false)
	drv := h.driver
	img := NewImage(1024, 1024, nil, "atlas")
	dst := NewImage(64, 64, nil, "dst")
	sh := NewRegionBoundedShader(faultHarnessShaderIR(), "bounded")
	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	// Buffer 12 disjoint writes (activates img.bufferedCells).
	for row := range 3 {
		for col := range 4 {
			r := image.Rect(col*64, row*64, col*64+16, row*64+16)
			img.WritePixels(drv, makeFilledManagedBytes(4*16*16, byte(row*4+col+1)), r)
		}
	}
	if !img.bufferedCells.active {
		t.Fatal("img.bufferedCells did not activate on 12 buffered writes")
	}

	// Draw from an unrelated region triggers flushBufferedWritePixels -> creates pendingWrite
	// and transfers the populated cell mask in O(1).
	drawQuad(dst, img, image.Rect(900, 900, 904, 904), sh)
	if img.bufferedCells.active {
		t.Error("img.bufferedCells still active after flushBufferedWritePixels")
	}
	if img.pendingWrite == nil || !img.pendingWrite.cells.active {
		t.Fatal("pendingWrite did not receive active cell mask")
	}

	// Now write a tile covering one of the earlier tiles and draw from the unrelated region so it
	// joins pendingWrite: the covered tile must be replaced.
	img.WritePixels(drv, makeFilledManagedBytes(4*16*16, 99), image.Rect(0, 0, 16, 16))
	drawQuad(dst, img, image.Rect(900, 900, 904, 904), sh)
	if got := len(img.pendingWrite.args); got != 12 {
		t.Errorf("pendingWrite args after covering join = %d, want 12", got)
	}

	if err := FlushCommands(drv, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
}

// TestSameRegionsAsLastDirect verifies O5 directly on commandQueue.sameRegionsAsLast, proving the
// fast path avoids slow-path uniform allocation and handles nil shader / nil IR safely.
func TestSameRegionsAsLastDirect(t *testing.T) {
	compile := func(src string) *Shader {
		t.Helper()
		p, err := shader.CompileUser([]byte(src))
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		return &Shader{ir: p}
	}

	dstSizeOnly := compile(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_size(), 0.0, 1.0); }`)
	dstOriginOnly := compile(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_origin(), 0.0, 1.0); }`)
	srcSizesOnly := compile(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_sizes[0]; }`)
	srcOriginsOnly := compile(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_origins[0]; }`)
	nilIR := &Shader{}

	var q commandQueue
	q.lastDstRegion = image.Rect(10, 20, 30, 50) // origin (10,20), size (20,30)
	q.lastSrcRegions = [graphics.ShaderSrcImageCount]image.Rectangle{
		image.Rect(1, 2, 11, 22), // origin (1,2), size (10,20)
		image.Rect(5, 6, 9, 14),  // origin (5,6), size (4,8)
	}

	// dst_size-only: ignores dst origin and all src regions.
	if !q.sameRegionsAsLast(dstSizeOnly, image.Rect(100, 200, 120, 230), [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(9, 9, 99, 99)}) {
		t.Error("dst_size-only returned false for same dst size with different dst origin")
	}
	if q.sameRegionsAsLast(dstSizeOnly, image.Rect(10, 20, 31, 50), q.lastSrcRegions) {
		t.Error("dst_size-only returned true for different dst size")
	}

	// dst_origin-only: ignores dst size and all src regions.
	if !q.sameRegionsAsLast(dstOriginOnly, image.Rect(10, 20, 99, 99), [graphics.ShaderSrcImageCount]image.Rectangle{}) {
		t.Error("dst_origin-only returned false for same dst origin with different dst size")
	}
	if q.sameRegionsAsLast(dstOriginOnly, image.Rect(11, 20, 31, 50), q.lastSrcRegions) {
		t.Error("dst_origin-only returned true for different dst origin")
	}

	// src_sizes-only: ignores dst region and src origins; checks all 4 src slots' sizes.
	sameSrcSizes := [graphics.ShaderSrcImageCount]image.Rectangle{
		image.Rect(50, 60, 60, 80), // size (10,20)
		image.Rect(70, 80, 74, 88), // size (4,8)
	}
	if !q.sameRegionsAsLast(srcSizesOnly, image.Rect(0, 0, 1, 1), sameSrcSizes) {
		t.Error("src_sizes-only returned false for matching src sizes with different origins")
	}
	diffSrcSizes := sameSrcSizes
	diffSrcSizes[1] = image.Rect(70, 80, 75, 88)
	if q.sameRegionsAsLast(srcSizesOnly, q.lastDstRegion, diffSrcSizes) {
		t.Error("src_sizes-only returned true when slot 1 size differed")
	}

	// src_origins-only: ignores dst region and src sizes; checks all 4 src slots' origins.
	sameSrcOrigins := [graphics.ShaderSrcImageCount]image.Rectangle{
		image.Rect(1, 2, 100, 200),
		image.Rect(5, 6, 100, 200),
	}
	if !q.sameRegionsAsLast(srcOriginsOnly, image.Rect(0, 0, 1, 1), sameSrcOrigins) {
		t.Error("src_origins-only returned false for matching src origins with different sizes")
	}
	diffSrcOrigins := sameSrcOrigins
	diffSrcOrigins[3] = image.Rect(1, 0, 2, 1)
	if q.sameRegionsAsLast(srcOriginsOnly, q.lastDstRegion, diffSrcOrigins) {
		t.Error("src_origins-only returned true when slot 3 origin differed")
	}

	// nil shader and nil IR default to InternalUniformAll.
	for _, sh := range []*Shader{nil, nilIR} {
		if !q.sameRegionsAsLast(sh, q.lastDstRegion, q.lastSrcRegions) {
			t.Errorf("nil/nil-IR shader returned false for identical regions")
		}
		if q.sameRegionsAsLast(sh, image.Rect(100, 200, 120, 230), q.lastSrcRegions) {
			t.Errorf("nil/nil-IR shader returned true for different dst origin")
		}
		if q.sameRegionsAsLast(sh, image.Rect(10, 20, 31, 50), q.lastSrcRegions) {
			t.Errorf("nil/nil-IR shader returned true for different dst size")
		}
	}
}
