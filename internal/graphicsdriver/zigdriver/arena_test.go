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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

func TestSlotAlignmentAndGrowth(t *testing.T) {
	var s slot
	s.init()

	if uintptr(unsafe.Pointer(&s.cmds[0]))%8 != 0 {
		t.Fatalf("initial cmds not 8B aligned")
	}
	if s.cmdCapBytes() != minCmdBytes {
		t.Fatalf("initial cmd cap = %d, want %d", s.cmdCapBytes(), minCmdBytes)
	}
	if len(s.payRaw) != 0 || len(s.payload) != 0 {
		t.Fatalf("expected lazy payload allocation on init, got payRaw=%d payload=%d", len(s.payRaw), len(s.payload))
	}

	// First heap payload write lazily allocates minPayloadBytes with 16B alignment.
	if off, ok := s.appendPayload([]byte{1, 2, 3, 4}); !ok || off != 0 {
		t.Fatalf("initial lazy appendPayload = (%d, %v), want (0, true)", off, ok)
	}
	if uintptr(unsafe.Pointer(&s.payload[0]))%16 != 0 {
		t.Fatalf("initial payload not 16B aligned")
	}
	if len(s.payload) != minPayloadBytes {
		t.Fatalf("initial payload cap = %d, want %d", len(s.payload), minPayloadBytes)
	}
	s.reset()

	// Grow cmds past minCmdBytes.
	for i := range 2000 {
		s.encodeNewImage(uint32(i+1), 16, 16, 16, 16, uint16(PixelFormatRGBA8), 0)
	}
	if s.cmdLen <= minCmdBytes {
		t.Fatalf("expected cmdLen > %d, got %d", minCmdBytes, s.cmdLen)
	}
	if uintptr(unsafe.Pointer(&s.cmds[0]))%8 != 0 {
		t.Fatalf("grown cmds not 8B aligned")
	}

	// Grow payload past minPayloadBytes with odd sizes and check 16B alignment of every offset.
	chunk := bytes.Repeat([]byte{0xAB}, 70*1024+3)
	for range 5 {
		off, ok := s.appendPayload(chunk)
		if !ok {
			t.Fatalf("appendPayload failed unexpectedly")
		}
		if off%16 != 0 {
			t.Fatalf("payload offset %d is not 16B aligned", off)
		}
		if !bytes.Equal(s.payload[off:int(off)+len(chunk)], chunk) {
			t.Fatalf("payload content mismatch at offset %d", off)
		}
	}
	if uintptr(unsafe.Pointer(&s.payload[0]))%16 != 0 {
		t.Fatalf("grown payload base not 16B aligned")
	}
}

func TestSlotUniformDeduplication(t *testing.T) {
	var s slot
	s.init()

	uniforms := make([]uint32, InternalUniformDwords+4)
	for i := range uniforms {
		uniforms[i] = uint32(0x100 + i)
	}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}
	v1 := graphicsdriver.UniformVersions{Internal: 10, User: 20}
	rs := RenderState{DepthFunc: DepthFuncLessEqual, DepthWrite: 1, CullMode: CullBack}

	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 0, Blend{}, rs, regions, uniforms, v1, 4) {
		t.Fatal("first encodeDrawTriangles failed")
	}
	payAfterFirst := s.payLen
	if payAfterFirst != int(InternalUniformBytes)+16 {
		t.Fatalf("payLen after first draw = %d, want %d", payAfterFirst, InternalUniformBytes+16)
	}

	// Same internal and user versions: payload must not grow.
	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 6, Blend{}, rs, regions, uniforms, v1, 4) {
		t.Fatal("second encodeDrawTriangles failed")
	}
	if s.payLen != payAfterFirst {
		t.Fatalf("payLen grew on duplicate versions: got %d, want %d", s.payLen, payAfterFirst)
	}

	// Verify both recorded CmdDrawTriangles reference identical offsets and preserve RenderState.
	cmdBytes := s.cmdBytes()
	const recSz = int(unsafe.Sizeof(CmdDrawTriangles{}) + unsafe.Sizeof(DrawRegion{}))
	c0 := (*CmdDrawTriangles)(unsafe.Pointer(&cmdBytes[0]))
	c1 := (*CmdDrawTriangles)(unsafe.Pointer(&cmdBytes[recSz]))
	if c0.InternalOffset != c1.InternalOffset || c0.UserOffset != c1.UserOffset {
		t.Fatalf("deduplicated offsets differ: c0=(%d,%d) c1=(%d,%d)",
			c0.InternalOffset, c0.UserOffset, c1.InternalOffset, c1.UserOffset)
	}
	if c0.RenderState != rs || c1.RenderState != rs {
		t.Fatalf("RenderState mismatch: c0=%+v c1=%+v want=%+v", c0.RenderState, c1.RenderState, rs)
	}

	// Change only user version: internal stays deduplicated, user appends 16B.
	v2 := graphicsdriver.UniformVersions{Internal: 10, User: 21}
	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 12, Blend{}, RenderState{}, regions, uniforms, v2, 4) {
		t.Fatal("third encodeDrawTriangles failed")
	}
	c2 := (*CmdDrawTriangles)(unsafe.Pointer(&cmdBytes[2*recSz]))
	if c2.InternalOffset != c0.InternalOffset {
		t.Fatalf("internal offset changed when version was unchanged: %d != %d", c2.InternalOffset, c0.InternalOffset)
	}
	if c2.UserOffset == c0.UserOffset {
		t.Fatalf("user offset did not change when user version changed")
	}
	if c2.UserOffset%16 != 0 {
		t.Fatalf("user offset %d not 16B aligned", c2.UserOffset)
	}

	// After reset(), dedup state is cleared so same version writes again at offset 0.
	s.reset()
	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 0, Blend{}, RenderState{}, regions, uniforms, v1, 4) {
		t.Fatal("encodeDrawTriangles after reset failed")
	}
	c3 := (*CmdDrawTriangles)(unsafe.Pointer(&s.cmdBytes()[0]))
	if c3.InternalOffset != 0 {
		t.Fatalf("internal offset after reset = %d, want 0", c3.InternalOffset)
	}
}

func TestSlotPinsAndReset(t *testing.T) {
	var s slot
	s.init()
	defer s.reset()

	vs := []float32{1, 2, 3, 4}
	is := []uint32{0, 1, 2}
	if err := s.encodeSetVerticesHost(vs, is); err != nil {
		t.Fatalf("encodeSetVerticesHost: %v", err)
	}

	if s.pinCount != 2 {
		t.Fatalf("expected 2 pinned vertex/index slices, got %d", s.pinCount)
	}
	cmd := (*CmdSetVertices)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cmd.Hdr.Flags != 0 || cmd.VertexFloatCount != 4 || cmd.IndexCount != 3 {
		t.Fatalf("unexpected HOST_PTR CmdSetVertices header: %+v", *cmd)
	}
	host := cmd.Host()
	if host.Vertices != uintptr(unsafe.Pointer(&vs[0])) || host.Indices != uintptr(unsafe.Pointer(&is[0])) {
		t.Fatalf("SetVertices raw pointers mismatch")
	}

	prevSeq := s.seq
	s.reset()
	if s.cmdLen != 0 || s.cmdCount != 0 || s.payLen != 0 {
		t.Fatalf("slot not cleared after reset")
	}
	if s.pinCount != 0 {
		t.Fatalf("pins not cleared after reset: %d", s.pinCount)
	}
	if s.seq != prevSeq+1 {
		t.Fatalf("seq did not increment on reset: got %d, want %d", s.seq, prevSeq+1)
	}
}

func TestSlotSharedSetVerticesZeroPinner(t *testing.T) {
	_, backing := allocAligned16(512)
	var sh sharedUploadArena
	if !sh.set(UploadArena{
		StructSize: uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:    7,
		Ptr:        uintptr(unsafe.Pointer(&backing[0])),
		Capacity:   uint64(len(backing)),
		Alignment:  16,
		Flags:      ArenaFlagGPUMapped | ArenaFlagCoherent,
	}) {
		t.Fatal("sharedUploadArena.set failed")
	}

	var s slot
	s.init()
	s.shared = &sh
	defer s.reset()

	// Odd cursor offset (4) tests alignment up to vAlign (64).
	sh.cursor = 4
	vs := []float32{1.5, 2.5, 3.5, 4.5, 5.5} // 20 B
	is := []uint32{0, 1, 2}                  // 12 B
	if !s.encodeSetVerticesShared(vs, is, 64) {
		t.Fatal("encodeSetVerticesShared failed")
	}
	if s.pinCount != 0 {
		t.Fatalf("shared SetVertices pinned %d slices, want 0", s.pinCount)
	}
	if !s.usingShared {
		t.Fatal("expected s.usingShared == true")
	}
	cmd := (*CmdSetVertices)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cmd.Hdr.Op != OpSetVertices || cmd.Hdr.Flags != VerticesFlagSharedArena || cmd.Hdr.Size != 40 {
		t.Fatalf("unexpected shared CmdSetVertices header: %+v", cmd.Hdr)
	}
	sv := cmd.Shared()
	// vOff = alignUp(4, 64) = 64, vEnd = 84, iOff = alignUp(84, 64) = 128, iEnd = 140.
	if sv.ArenaID != 7 || sv.VOffset != 64 || sv.VBytes != 20 || sv.IOffset != 128 || sv.IBytes != 12 {
		t.Fatalf("unexpected VerticesShared = %+v", *sv)
	}
	if sh.cursor != 140 {
		t.Fatalf("sh.cursor = %d, want 140", sh.cursor)
	}
	for i, want := range vs {
		gotBits := binary.LittleEndian.Uint32(sh.buf[int(sv.VOffset)+i*4:])
		if gotBits != math.Float32bits(want) {
			t.Fatalf("vertex[%d] = %v, want %v", i, math.Float32frombits(gotBits), want)
		}
	}
	for i, want := range is {
		got := binary.LittleEndian.Uint32(sh.buf[int(sv.IOffset)+i*4:])
		if got != want {
			t.Fatalf("index[%d] = %d, want %d", i, got, want)
		}
	}

	// Pre-flight overflow check: vertex+index exceeding remaining arena bytes must not mutate slot/cursor.
	savedCmdLen, savedCmdCount, savedCursor := s.cmdLen, s.cmdCount, sh.cursor
	bigVerts := make([]float32, 100) // 400 B > remaining 372 B
	if s.encodeSetVerticesShared(bigVerts, is, 16) {
		t.Fatal("expected oversized shared SetVertices to return false")
	}
	if s.cmdLen != savedCmdLen || s.cmdCount != savedCmdCount || sh.cursor != savedCursor {
		t.Fatalf("slot mutated on shared SetVertices overflow")
	}

	// With forceHeap set on a clean slot, shared SetVertices refuses and leaves shared untouched.
	sh.advanceBatch()
	s.reset()
	cursorBefore := sh.cursor
	s.forceHeap = true
	if s.encodeSetVerticesShared(vs, is, 16) {
		t.Fatal("expected forceHeap slot to reject encodeSetVerticesShared")
	}
	if sh.cursor != cursorBefore || s.pinCount != 0 {
		t.Fatalf("forceHeap rejection mutated state")
	}
}

func TestSlotClearDepthEncoding(t *testing.T) {
	var s slot
	s.init()

	s.encodeClearDepth(9, 0.75, image.Rect(1, 2, 10, 20))
	cmd := (*CmdClearDepth)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cmd.Hdr.Op != OpClearDepth || cmd.Hdr.Size != 32 || cmd.Hdr.Flags != 0 {
		t.Fatalf("unexpected ClearDepth header: %+v", cmd.Hdr)
	}
	if cmd.ImageID != 9 || cmd.Depth != 0.75 || cmd.Rect != (Rect{X0: 1, Y0: 2, X1: 10, Y1: 20}) {
		t.Fatalf("unexpected ClearDepth record: %+v", *cmd)
	}
}

func TestSlotPayloadOverflowLeavesSlotUnmodified(t *testing.T) {
	var s slot
	s.init()
	s.maxPayload = 128

	pix := make([]byte, 80)
	args := []graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 5, 4)}}
	if !s.encodeWritePixels(1, 4, args) {
		t.Fatal("first WritePixels should fit")
	}
	savedCmdLen := s.cmdLen
	savedCmdCount := s.cmdCount
	savedPayLen := s.payLen

	// Second WritePixels would need align16(80)+80 = 160 > 128 -> must fail cleanly.
	if s.encodeWritePixels(1, 4, args) {
		t.Fatal("second WritePixels should overflow")
	}
	if s.cmdLen != savedCmdLen || s.cmdCount != savedCmdCount || s.payLen != savedPayLen {
		t.Fatalf("slot mutated on overflow: got (%d,%d,%d), want (%d,%d,%d)",
			s.cmdLen, s.cmdCount, s.payLen, savedCmdLen, savedCmdCount, savedPayLen)
	}
}

func TestSlotSetDamageEncoding(t *testing.T) {
	var s slot
	s.init()

	const surfHandle uint64 = (uint64(3) << 32) | 7

	// Full damage (nil).
	s.encodeSetDamage(surfHandle, nil)
	cFull := (*CmdSetDamage)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cFull.Hdr.Op != OpSetDamage || cFull.Hdr.Size != 24 || cFull.SurfaceHandle != surfHandle || cFull.Count != DamageFull {
		t.Fatalf("unexpected full damage record: %+v", *cFull)
	}

	// Explicit rects.
	off := s.cmdLen
	s.encodeSetDamage(surfHandle, []image.Rectangle{image.Rect(1, 2, 3, 4), image.Rect(5, 6, 7, 8)})
	cRects := (*CmdSetDamage)(unsafe.Pointer(&s.cmdBytes()[off]))
	if cRects.Hdr.Size != 24+2*16 || cRects.SurfaceHandle != surfHandle || cRects.Count != 2 {
		t.Fatalf("unexpected explicit damage record: %+v", *cRects)
	}

	// Empty (non-nil) damage.
	off2 := s.cmdLen
	s.encodeSetDamage(surfHandle, []image.Rectangle{})
	cEmpty := (*CmdSetDamage)(unsafe.Pointer(&s.cmdBytes()[off2]))
	if cEmpty.Hdr.Size != 24 || cEmpty.SurfaceHandle != surfHandle || cEmpty.Count != 0 {
		t.Fatalf("unexpected empty damage record: %+v", *cEmpty)
	}
}

func TestRingSlotsAndShrink(t *testing.T) {
	var r2 ring
	r2.init(2)
	if r2.n != 2 {
		t.Fatalf("ring(2).n = %d, want 2", r2.n)
	}
	s0 := r2.cur()
	r2.advance()
	s1 := r2.cur()
	r2.advance()
	if s0 == s1 || r2.cur() != s0 {
		t.Fatalf("2-slot ring did not wrap properly")
	}

	var r3 ring
	r3.init(3)
	if r3.n != 3 {
		t.Fatalf("ring(3).n = %d, want 3", r3.n)
	}
	seen := map[*slot]bool{}
	for range 3 {
		seen[r3.cur()] = true
		r3.advance()
	}
	if len(seen) != 3 {
		t.Fatalf("3-slot ring visited %d distinct slots, want 3", len(seen))
	}

	// Grow slot capacities well above minimum, then advance frame clock past 2*Window and shrink.
	s := r3.cur()
	bigChunk := make([]byte, 1<<20) // 1 MiB
	if _, ok := s.appendPayload(bigChunk); !ok {
		t.Fatal("appendPayload 1 MiB failed")
	}
	for i := range 4000 {
		s.encodeNewImage(uint32(i+1), 8, 8, 16, 16, uint16(PixelFormatRGBA8), 0)
	}
	grownCmdCap := s.cmdCapBytes()
	grownPayCap := len(s.payload)
	if grownCmdCap <= minCmdBytes*2 || grownPayCap <= minPayloadBytes*2 {
		t.Fatalf("expected grown capacities > 2x min, got cmd=%d pay=%d", grownCmdCap, grownPayCap)
	}

	s.reset()
	s.shrink(grownCmdCap, grownPayCap)
	if s.cmdCapBytes() != grownCmdCap || len(s.payload) != grownPayCap {
		t.Fatalf("slot shrunk prematurely while peak was still high")
	}

	for range 2*recent.Window + 1 {
		recent.Advance()
	}
	s.shrink(64, 128)
	if s.cmdCapBytes() != minCmdBytes {
		t.Fatalf("cmdCap after idle window = %d, want %d", s.cmdCapBytes(), minCmdBytes)
	}
	if len(s.payload) != minPayloadBytes {
		t.Fatalf("payload cap after idle window = %d, want %d", len(s.payload), minPayloadBytes)
	}
	if uintptr(unsafe.Pointer(&s.payload[0]))%16 != 0 {
		t.Fatalf("shrunk payload not 16B aligned")
	}
}

func TestSlotSharedUploadArena(t *testing.T) {
	_, backing := allocAligned16(2048)

	var sh sharedUploadArena
	ok := sh.set(UploadArena{
		StructSize: uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:    1,
		Ptr:        uintptr(unsafe.Pointer(&backing[0])),
		Capacity:   uint64(len(backing)),
		Alignment:  64,
		Flags:      ArenaFlagGPUMapped | ArenaFlagCoherent,
	})
	if !ok {
		t.Fatal("sharedUploadArena.set failed")
	}

	var s slot
	s.init()
	s.shared = &sh

	// Batch 1: multi-region WritePixels uses shared arena directly with 64B alignment and zero heap allocation.
	p0 := bytes.Repeat([]byte{0x11}, 20)
	p1 := bytes.Repeat([]byte{0x22}, 36)
	args := []graphicsdriver.PixelsArgs{
		{Pixels: p0, Region: image.Rect(0, 0, 5, 1)},
		{Pixels: p1, Region: image.Rect(0, 1, 9, 2)},
	}
	if !s.encodeWritePixels(1, 4, args) {
		t.Fatal("encodeWritePixels in shared arena failed")
	}
	if !s.usingShared {
		t.Fatal("expected s.usingShared == true")
	}
	if len(s.payRaw) != 0 || len(s.payload) != 0 {
		t.Fatalf("shared arena path unexpectedly allocated Go heap payload: raw=%d pay=%d", len(s.payRaw), len(s.payload))
	}

	var b Batch
	s.fillBatch(&b)
	if b.Payload != uintptr(unsafe.Pointer(&sh.buf[0])) {
		t.Fatalf("batch 1 Payload = %#x, want %#x", b.Payload, uintptr(unsafe.Pointer(&sh.buf[0])))
	}
	// p0 at [0:20], aligned to 64 -> p1 at [64:100] -> PayloadLen == 100.
	if b.PayloadLen != 100 {
		t.Fatalf("batch 1 PayloadLen = %d, want 100", b.PayloadLen)
	}
	if !bytes.Equal(sh.buf[0:20], p0) || !bytes.Equal(sh.buf[64:100], p1) {
		t.Fatal("shared arena pixel payload mismatch")
	}

	sh.advanceBatch()
	s.reset()
	if sh.batchStart != 128 || sh.cursor != 128 {
		t.Fatalf("after advanceBatch: batchStart=%d cursor=%d, want 128,128", sh.batchStart, sh.cursor)
	}

	// Batch 2: DrawTriangles with uniform dedup starts at batchStart=128 with relative offset 0.
	uniforms := make([]uint32, InternalUniformDwords+4)
	for i := range uniforms {
		uniforms[i] = uint32(0x200 + i)
	}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: 6}}
	v1 := graphicsdriver.UniformVersions{Internal: 1, User: 2}
	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 0, Blend{}, RenderState{}, regions, uniforms, v1, 4) {
		t.Fatal("first shared DrawTriangles failed")
	}
	cursorAfterFirst := sh.cursor
	if !s.encodeDrawTriangles(1, 2, [MaxSrcImages]uint32{3}, 6, Blend{}, RenderState{}, regions, uniforms, v1, 4) {
		t.Fatal("second deduplicated shared DrawTriangles failed")
	}
	if sh.cursor != cursorAfterFirst {
		t.Fatalf("shared cursor grew on deduplicated draw: %d != %d", sh.cursor, cursorAfterFirst)
	}
	s.fillBatch(&b)
	if b.Payload != uintptr(unsafe.Pointer(&sh.buf[128])) {
		t.Fatalf("batch 2 Payload = %#x, want %#x", b.Payload, uintptr(unsafe.Pointer(&sh.buf[128])))
	}
	// InternalUniformBytes (288) aligned to 64 -> 320, plus 16 user bytes -> 336.
	if b.PayloadLen != 336 {
		t.Fatalf("batch 2 PayloadLen = %d, want 336", b.PayloadLen)
	}
	cmd0 := (*CmdDrawTriangles)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cmd0.InternalOffset != 0 || cmd0.UserOffset != 320 {
		t.Fatalf("shared draw relative offsets = (%d, %d), want (0, 320)", cmd0.InternalOffset, cmd0.UserOffset)
	}

	// Multi-region pre-flight check: if total exceeds remaining shared space, nothing is mutated.
	savedCmdLen, savedCmdCount, savedCursor := s.cmdLen, s.cmdCount, sh.cursor
	big := make([]byte, 900)
	overflowArgs := []graphicsdriver.PixelsArgs{
		{Pixels: big, Region: image.Rect(0, 0, 225, 1)},
		{Pixels: big, Region: image.Rect(0, 1, 225, 2)},
	}
	if s.encodeWritePixels(1, 4, overflowArgs) {
		t.Fatal("expected multi-region WritePixels to overflow shared arena")
	}
	if s.cmdLen != savedCmdLen || s.cmdCount != savedCmdCount || sh.cursor != savedCursor {
		t.Fatalf("slot/shared mutated on overflow: cmdLen=%d/%d cmdCount=%d/%d cursor=%d/%d",
			s.cmdLen, savedCmdLen, s.cmdCount, savedCmdCount, sh.cursor, savedCursor)
	}

	sh.advanceBatch()
	s.reset()

	// Single-batch Go heap fallback when rotation fails: shared cursor stays untouched,
	// and reset() restores shared arena mode on the following batch.
	cursorBeforeFallback := sh.cursor
	s.forceHeap = true
	if !s.encodeWritePixels(1, 4, []graphicsdriver.PixelsArgs{{Pixels: p0, Region: image.Rect(0, 0, 5, 1)}}) {
		t.Fatal("heap fallback encodeWritePixels failed")
	}
	if s.usingShared {
		t.Fatal("expected s.usingShared == false during forceHeap fallback")
	}
	if sh.cursor != cursorBeforeFallback {
		t.Fatalf("shared cursor advanced during heap fallback: %d != %d", sh.cursor, cursorBeforeFallback)
	}
	s.fillBatch(&b)
	if b.Payload != uintptr(unsafe.Pointer(&s.payload[0])) || b.PayloadLen != 20 {
		t.Fatalf("heap fallback batch mismatch: ptr=%#x len=%d", b.Payload, b.PayloadLen)
	}

	s.reset()
	if !s.useShared() {
		t.Fatal("expected slot to resume shared arena mode after reset()")
	}
}

func TestSlotSharedUploadArenaPitchedWritePixels(t *testing.T) {
	_, backing := allocAligned16(4096)

	var sh sharedUploadArena
	ok := sh.set(UploadArena{
		StructSize:        uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:           1,
		Ptr:               uintptr(unsafe.Pointer(&backing[0])),
		Capacity:          uint64(len(backing)),
		Alignment:         512,
		Flags:             ArenaFlagGPUMapped | ArenaFlagCoherent,
		RowPitchAlignment: 256,
	})
	if !ok {
		t.Fatal("sharedUploadArena.set failed")
	}

	var s slot
	s.init()
	s.shared = &sh

	// 5x3 RGBA8: rowBytes=20, pitched row stride=256 -> payloadLen = 2*256 + 20 = 532.
	const w, h, bpp = 5, 3, 4
	pix := make([]byte, w*h*bpp)
	for i := range pix {
		pix[i] = byte(i + 1)
	}
	args := []graphicsdriver.PixelsArgs{
		{Pixels: pix, Region: image.Rect(0, 0, w, h)},
	}
	if !s.encodeWritePixels(1, bpp, args) {
		t.Fatal("pitched encodeWritePixels failed")
	}
	if !s.usingShared {
		t.Fatal("expected s.usingShared == true")
	}

	cmd := (*CmdWritePixels)(unsafe.Pointer(&s.cmdBytes()[0]))
	if cmd.Hdr.Op != OpWritePixels || cmd.Hdr.Aux != 256 {
		t.Fatalf("CmdWritePixels header = %+v, want Op=%d Aux=256", cmd.Hdr, OpWritePixels)
	}
	reg := (*PixelsRegion)(unsafe.Pointer(&s.cmdBytes()[unsafe.Sizeof(CmdWritePixels{})]))
	const wantLen = 2*256 + w*bpp
	if reg.PayloadOffset != 0 || reg.PayloadLen != wantLen {
		t.Fatalf("PixelsRegion = (%d, %d), want (0, %d)", reg.PayloadOffset, reg.PayloadLen, wantLen)
	}
	for y := range h {
		wantRow := pix[y*w*bpp : (y+1)*w*bpp]
		gotRow := sh.buf[y*256 : y*256+w*bpp]
		if !bytes.Equal(gotRow, wantRow) {
			t.Fatalf("row %d mismatch: got %v, want %v", y, gotRow, wantRow)
		}
	}

	// Verify writePixelsNeed matches actual cursor advancement for multi-region pitched writes.
	sh.advanceBatch()
	s.reset()
	need, needOK := sh.writePixelsNeed([]graphicsdriver.PixelsArgs{
		{Pixels: pix, Region: image.Rect(0, 0, w, h)},
		{Pixels: pix, Region: image.Rect(0, h, w, 2*h)},
	}, bpp)
	// Region 0: 532B, aligned to 512 -> 1024; Region 1: 532B -> total 1556B.
	if !needOK || need != 1024+wantLen {
		t.Fatalf("writePixelsNeed = (%d, %v), want (%d, true)", need, needOK, 1024+wantLen)
	}

	// Overflow pre-flight leaves slot and cursor untouched.
	sh.batchStart = len(sh.buf) - 512
	sh.cursor = sh.batchStart
	savedCmdLen, savedCmdCount, savedCursor := s.cmdLen, s.cmdCount, sh.cursor
	if s.encodeWritePixels(1, bpp, args) {
		t.Fatal("expected pitched WritePixels to overflow remaining 512B")
	}
	if s.cmdLen != savedCmdLen || s.cmdCount != savedCmdCount || sh.cursor != savedCursor {
		t.Fatalf("slot mutated on pitched overflow")
	}

	// Heap fallback must encode tightly packed rows with Aux == 0.
	s.forceHeap = true
	if !s.encodeWritePixels(1, bpp, args) {
		t.Fatal("heap fallback encodeWritePixels failed")
	}
	heapCmd := (*CmdWritePixels)(unsafe.Pointer(&s.cmdBytes()[0]))
	if heapCmd.Hdr.Aux != 0 {
		t.Fatalf("heap fallback Aux = %d, want 0", heapCmd.Hdr.Aux)
	}
	heapReg := (*PixelsRegion)(unsafe.Pointer(&s.cmdBytes()[unsafe.Sizeof(CmdWritePixels{})]))
	if heapReg.PayloadLen != uint32(len(pix)) {
		t.Fatalf("heap fallback PayloadLen = %d, want %d", heapReg.PayloadLen, len(pix))
	}
}

func TestStatusErrorAndSentinelIsDeviceLost(t *testing.T) {
	type deviceLostChecker interface {
		IsDeviceLost() bool
	}

	lostErr := statusToError("submit", StatusErrDeviceLost, []byte("gpu reset\x00"))
	dl, ok := lostErr.(deviceLostChecker)
	if !ok || !dl.IsDeviceLost() {
		t.Fatalf("statusToError(StatusErrDeviceLost): IsDeviceLost = (%v, %v), want (true, true)", ok, dl != nil && dl.IsDeviceLost())
	}
	if !errors.Is(lostErr, ErrDeviceLost) {
		t.Fatalf("errors.Is(lostErr, ErrDeviceLost) = false, want true")
	}

	// Sentinel ErrDeviceLost itself (and wrapped forms) must also report IsDeviceLost() == true.
	dlSentinel, ok := ErrDeviceLost.(deviceLostChecker)
	if !ok || !dlSentinel.IsDeviceLost() {
		t.Fatalf("ErrDeviceLost: IsDeviceLost = (%v, %v), want (true, true)", ok, dlSentinel != nil && dlSentinel.IsDeviceLost())
	}
	wrapped := fmt.Errorf("outer: %w", ErrDeviceLost)
	if !errors.Is(wrapped, ErrDeviceLost) {
		t.Fatalf("errors.Is(wrapped, ErrDeviceLost) = false, want true")
	}

	// Non-device-lost status errors must return IsDeviceLost() == false.
	for _, code := range []int32{
		StatusErrInvalidArgument,
		StatusErrOutOfMemory,
		StatusErrUnknownHandle,
		StatusErrSurfaceLost,
		StatusErrInternal,
	} {
		err := statusToError("op", code, nil)
		c, ok := err.(deviceLostChecker)
		if !ok {
			t.Fatalf("status %d: expected IsDeviceLost method", code)
		}
		if c.IsDeviceLost() {
			t.Fatalf("status %d: IsDeviceLost() = true, want false", code)
		}
	}
}

func TestSharedUploadArenaRejectsZeroArenaIDAndClearsOnInvalidDescriptor(t *testing.T) {
	_, backing := allocAligned16(1024)
	var sh sharedUploadArena

	if sh.set(UploadArena{
		StructSize: uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:    0,
		Ptr:        uintptr(unsafe.Pointer(&backing[0])),
		Capacity:   uint64(len(backing)),
		Alignment:  16,
	}) {
		t.Fatalf("sharedUploadArena.set accepted ArenaID == 0, want false")
	}
	if sh.enabled {
		t.Fatalf("sharedUploadArena.enabled = true after rejected set")
	}

	// Seed a valid arena, then simulate native acquireUploadArena returning StatusOK
	// with a malformed UploadArena (ArenaID == 0): acquireSharedArena must clear the stale arena.
	if !sh.set(UploadArena{
		StructSize: uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:    42,
		Ptr:        uintptr(unsafe.Pointer(&backing[0])),
		Capacity:   uint64(len(backing)),
		Alignment:  16,
	}) {
		t.Fatalf("valid sharedUploadArena.set failed")
	}
	backingPtr := uintptr(unsafe.Pointer(&backing[0]))
	backingCap := uint64(len(backing))
	// The callback returns uintptr: on Windows purego.NewCallback delegates to
	// syscall.NewCallback, which requires exactly one uintptr-sized result. The
	// loader's call5 truncates the uintptr back to the int32 status code.
	fnAcquire := purego.NewCallback(func(dev uintptr, minBytes uint64, out *UploadArena, errBuf *byte, errLen uintptr) uintptr {
		*out = UploadArena{
			StructSize: uint32(unsafe.Sizeof(UploadArena{})),
			ArenaID:    0, // malformed despite StatusOK
			Ptr:        backingPtr,
			Capacity:   backingCap,
			Alignment:  16,
		}
		return uintptr(StatusOK)
	})
	g := &Graphics{
		dev: 1,
		caps: DriverCaps{
			Flags:               CapFlagSharedUploadArena,
			MaxUploadArenaBytes: 1 << 20,
		},
		shared: sh,
		lib: &library{
			fnAcquireUploadArena: fnAcquire,
		},
	}
	if g.acquireSharedArena(64) {
		t.Fatalf("acquireSharedArena succeeded with ArenaID == 0, want false")
	}
	if g.shared.enabled || g.shared.arenaID != 0 || g.shared.buf != nil {
		t.Fatalf("acquireSharedArena did not clear stale shared arena after StatusOK + invalid descriptor: %+v", g.shared)
	}
}

func TestSetVerticesRejectsUint32ByteLengthOverflow(t *testing.T) {
	const maxValidCount = math.MaxUint32 / 4 // 1073741823 * 4 == 4294967292 <= MaxUint32
	if err := validateSetVerticesLen(maxValidCount, maxValidCount); err != nil {
		t.Fatalf("validateSetVerticesLen(maxValidCount) = %v, want nil", err)
	}
	if err := validateSetVerticesLen(maxValidCount+1, 3); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("validateSetVerticesLen(overflow vertices) = %v, want ErrInvalidArgument", err)
	}
	if err := validateSetVerticesLen(3, maxValidCount+1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("validateSetVerticesLen(overflow indices) = %v, want ErrInvalidArgument", err)
	}
	if err := validateSetVerticesLen(-1, 3); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("validateSetVerticesLen(negative vertices) = %v, want ErrInvalidArgument", err)
	}
}

func TestSurfaceSetDamageCanonClampAndFilter(t *testing.T) {
	g := &Graphics{}
	s := &Surface{
		g:    g,
		id:   1,
		caps: SurfaceCaps{Flags: SurfaceCapFlagDamage},
	}

	// Inverted rect, partially negative rect, fully negative rect, zero-area rect, and valid rect.
	s.SetDamage([]image.Rectangle{
		{Min: image.Pt(20, 30), Max: image.Pt(10, 5)},   // inverted -> (10,5)-(20,30)
		{Min: image.Pt(-5, -10), Max: image.Pt(15, 8)},  // clamped -> (0,0)-(15,8)
		{Min: image.Pt(-20, -10), Max: image.Pt(-1, 5)}, // clamped Min.X=0 >= Max.X=-1 -> empty, filtered
		{Min: image.Pt(4, 4), Max: image.Pt(4, 10)},     // zero-width -> filtered
		{Min: image.Pt(2, 3), Max: image.Pt(6, 9)},      // preserved
	})

	want := []image.Rectangle{
		image.Rect(10, 5, 20, 30),
		image.Rect(0, 0, 15, 8),
		image.Rect(2, 3, 6, 9),
	}
	if s.damageFull {
		t.Fatalf("damageFull = true for non-nil rects, want false")
	}
	if !s.damageDirty {
		t.Fatalf("damageDirty = false after SetDamage, want true")
	}
	if len(s.damageRects) != len(want) {
		t.Fatalf("damageRects = %v, want %v", s.damageRects, want)
	}
	for i := range want {
		if s.damageRects[i] != want[i] {
			t.Fatalf("damageRects[%d] = %v, want %v", i, s.damageRects[i], want[i])
		}
	}

	// nil sets damageFull=true and clears rects.
	s.SetDamage(nil)
	if !s.damageFull || len(s.damageRects) != 0 {
		t.Fatalf("SetDamage(nil): damageFull=%v len=%d, want true, 0", s.damageFull, len(s.damageRects))
	}
}

func TestSharedDefaultCapDoesNotRatchetUpward(t *testing.T) {
	_, smallBuf := allocAligned16(4096)
	_, spikeBuf := allocAligned16(16384)
	smallPtr := uintptr(unsafe.Pointer(&smallBuf[0]))
	spikePtr := uintptr(unsafe.Pointer(&spikeBuf[0]))

	var (
		nextID       uint32
		returnSpike  bool
		acquireCalls int
		lastMinBytes uint64
	)
	fnAcquire := purego.NewCallback(func(dev uintptr, minBytes uint64, out *UploadArena, errBuf *byte, errLen uintptr) uintptr {
		acquireCalls++
		lastMinBytes = minBytes
		nextID++
		ptr, capBytes := smallPtr, uint64(len(smallBuf))
		if minBytes > uint64(len(smallBuf)) || returnSpike {
			ptr, capBytes = spikePtr, uint64(len(spikeBuf))
		}
		*out = UploadArena{
			StructSize: uint32(unsafe.Sizeof(UploadArena{})),
			ArenaID:    nextID,
			Ptr:        ptr,
			Capacity:   capBytes,
			Alignment:  16,
			Flags:      ArenaFlagGPUMapped | ArenaFlagCoherent,
		}
		return uintptr(StatusOK)
	})

	g := &Graphics{
		dev: 1,
		caps: DriverCaps{
			Flags:               CapFlagSharedUploadArena,
			MaxUploadArenaBytes: 1 << 20,
		},
		lib: &library{fnAcquireUploadArena: fnAcquire},
	}

	// Initial minBytes==0 acquisition establishes sharedDefaultCap = 4096.
	if !g.acquireSharedArena(0) {
		t.Fatal("initial acquireSharedArena(0) failed")
	}
	if g.sharedDefaultCap != len(smallBuf) {
		t.Fatalf("sharedDefaultCap = %d, want %d", g.sharedDefaultCap, len(smallBuf))
	}

	// Spike acquisition grows g.shared.buf to 16384 without raising sharedDefaultCap.
	if !g.acquireSharedArena(8192) {
		t.Fatal("spike acquireSharedArena(8192) failed")
	}
	if len(g.shared.buf) != len(spikeBuf) || g.sharedDefaultCap != len(smallBuf) {
		t.Fatalf("after spike: buf=%d defaultCap=%d, want %d/%d", len(g.shared.buf), g.sharedDefaultCap, len(spikeBuf), len(smallBuf))
	}

	// Even if a minBytes==0 rotation receives a spike-sized buffer, sharedDefaultCap MUST NOT ratchet upward.
	returnSpike = true
	g.shrinkSharedArena()
	if g.sharedDefaultCap != len(smallBuf) {
		t.Fatalf("sharedDefaultCap ratcheted upward to %d, want %d", g.sharedDefaultCap, len(smallBuf))
	}
	if len(g.shared.buf) != len(spikeBuf) {
		t.Fatalf("expected spike buffer while returnSpike=true")
	}

	// Subsequent shrinkSharedArena must still attempt to shrink and succeed once a default buffer is available.
	returnSpike = false
	prevCalls := acquireCalls
	g.shrinkSharedArena()
	if acquireCalls != prevCalls+1 || lastMinBytes != 0 {
		t.Fatalf("shrinkSharedArena did not retry acquireUploadArena(0): calls=%d->%d minBytes=%d", prevCalls, acquireCalls, lastMinBytes)
	}
	if len(g.shared.buf) != len(smallBuf) {
		t.Fatalf("after shrink: len(g.shared.buf) = %d, want %d", len(g.shared.buf), len(smallBuf))
	}

	// If initial default acquisition somehow started large, a smaller minBytes==0 ratchets sharedDefaultCap downward.
	g.sharedDefaultCap = len(spikeBuf)
	if !g.acquireSharedArena(0) {
		t.Fatal("acquireSharedArena(0) downward ratchet failed")
	}
	if g.sharedDefaultCap != len(smallBuf) {
		t.Fatalf("sharedDefaultCap = %d, want downward ratchet to %d", g.sharedDefaultCap, len(smallBuf))
	}
}

func TestNarrowingUint32Validation(t *testing.T) {
	g := &Graphics{
		caps: DriverCaps{
			Flags:        CapFlagInstancedQuads,
			ShaderFormat: ShaderFormatMSL,
		},
	}
	g.ring.init(2)

	// NewShader must reject UniformDwordCount >= 1<<32 that would wrap past MaxUserUniformDwords on uint32 cast.
	type dummySource struct{ graphicsdriver.ShaderSource }
	_, err := g.NewShader(&graphicsdriver.ShaderDescriptor{
		Source:            dummySource{},
		UniformDwordCount: (1 << 32) + 1,
	})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("NewShader(UniformDwordCount=(1<<32)+1) = %v, want ErrInvalidArgument", err)
	}

	dst := &Image{g: g, id: 1}
	sh := &Shader{g: g, id: 1}
	uniforms := make([]uint32, InternalUniformDwords)
	vers := graphicsdriver.UniformVersions{Internal: 1}
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// DrawTriangles must reject >MaxUint32 indexOffset and negative / >MaxUint32 IndexCount without mutating the slot.
	for _, tc := range []struct {
		name   string
		offset int
		count  int
	}{
		{"offset_overflow", 1 << 32, 3},
		{"negative_count", 0, -1},
		{"count_overflow", 0, 1 << 32},
	} {
		err := g.DrawTriangles(
			dst, srcs, sh,
			[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 4, 4), IndexCount: tc.count}},
			tc.offset, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, vers,
		)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("DrawTriangles(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
		if g.ring.cur().cmdCount != 0 {
			t.Fatalf("DrawTriangles(%s) encoded command into slot (cmdCount=%d)", tc.name, g.ring.cur().cmdCount)
		}
	}

	// DrawQuads must reject >MaxUint32 quadOffset and negative / >MaxUint32 QuadCount without mutating the slot.
	for _, tc := range []struct {
		name   string
		offset int
		count  int
	}{
		{"offset_overflow", 1 << 32, 1},
		{"negative_count", 0, -1},
		{"count_overflow", 0, 1 << 32},
	} {
		err := g.DrawQuads(
			dst, srcs, sh,
			[]graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 4, 4), QuadCount: tc.count}},
			tc.offset, graphicsdriver.BlendCopy, uniforms, vers,
		)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("DrawQuads(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
		if g.ring.cur().cmdCount != 0 {
			t.Fatalf("DrawQuads(%s) encoded command into slot (cmdCount=%d)", tc.name, g.ring.cur().cmdCount)
		}
	}
}

// Verification for [zig_bridge_core-O3]: shared WC alignment gaps are NOT zero-filled (while heap
// payload gaps stay zero-filled for deterministic golden serialization), UploadArena.Reserved
// controls uniform alignment separately from texture alignment, and >4 KiB shared user uniforms
// align to 256 B on Metal-style 16 B arenas.
func TestSharedArenaWCNoGapClearAndUniformAlignment(t *testing.T) {
	// 1. Shared arena skips zero-filling alignment padding gaps across all shared writers.
	_, backing := allocAligned16(8192)
	for i := range backing {
		backing[i] = 0xCC
	}
	var sh sharedUploadArena
	if !sh.set(UploadArena{
		StructSize:        uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:           1,
		Ptr:               uintptr(unsafe.Pointer(&backing[0])),
		Capacity:          uint64(len(backing)),
		Alignment:         512,
		Flags:             ArenaFlagGPUMapped | ArenaFlagCoherent,
		RowPitchAlignment: 256,
		Reserved:          256, // uniform alignment decoupled from 512 B texture alignment
	}) {
		t.Fatal("sharedUploadArena.set failed")
	}

	var s slot
	s.init()
	s.shared = &sh

	// Odd cursor (4) -> appendPayload aligns to 512; gap [4:512) must remain 0xCC.
	sh.cursor = 4
	if off, ok := s.appendPayload([]byte{1, 2, 3, 4}); !ok || off != 512 {
		t.Fatalf("appendPayload = (%d, %v), want (512, true)", off, ok)
	}
	for i := 4; i < 512; i++ {
		if sh.buf[i] != 0xCC {
			t.Fatalf("WC gap byte at %d was overwritten with %#x, want 0xCC", i, sh.buf[i])
		}
	}

	// SetVerticesShared: gap between cursor (516) and vOff (528) and between vEnd and iOff must stay 0xCC.
	vs := []float32{1, 2, 3} // 12 B
	is := []uint32{0, 1, 2}  // 12 B
	if !s.encodeSetVerticesShared(vs, is, 64) {
		t.Fatal("encodeSetVerticesShared failed")
	}
	// vOff = alignUp(516, 64) = 576, vEnd = 588, iOff = alignUp(588, 64) = 640.
	for i := 516; i < 576; i++ {
		if sh.buf[i] != 0xCC {
			t.Fatalf("SetVertices vOff gap byte at %d = %#x, want 0xCC", i, sh.buf[i])
		}
	}
	for i := 588; i < 640; i++ {
		if sh.buf[i] != 0xCC {
			t.Fatalf("SetVertices iOff gap byte at %d = %#x, want 0xCC", i, sh.buf[i])
		}
	}

	// SetQuadsShared: gap between cursor (652) and qOff (704) must stay 0xCC.
	quads := []graphics.QuadInstance{{DstX0: 1, DstY0: 2}}
	if !s.encodeSetQuadsShared(quads, 64) {
		t.Fatal("encodeSetQuadsShared failed")
	}
	for i := 652; i < 704; i++ {
		if sh.buf[i] != 0xCC {
			t.Fatalf("SetQuads qOff gap byte at %d = %#x, want 0xCC", i, sh.buf[i])
		}
	}

	// Pitched WritePixels: gap before aligned pixel offset must stay 0xCC.
	sh.cursor = 756
	pix := bytes.Repeat([]byte{0x55}, 5*2*4)
	if off, _, ok := s.appendPitchedPixels(pix, image.Rect(0, 0, 5, 2), 4, 256); !ok || off != 1024 {
		t.Fatalf("appendPitchedPixels = (%d, %v), want (1024, true)", off, ok)
	}
	for i := 756; i < 1024; i++ {
		if sh.buf[i] != 0xCC {
			t.Fatalf("appendPitchedPixels gap byte at %d = %#x, want 0xCC", i, sh.buf[i])
		}
	}

	// 2. Heap payload MUST still zero-fill alignment gaps (golden serialization determinism).
	var heapSlot slot
	heapSlot.init()
	if _, ok := heapSlot.appendPayload([]byte{0xAA}); !ok {
		t.Fatal("heap appendPayload 1 failed")
	}
	for i := 1; i < 16; i++ {
		heapSlot.payload[i] = 0xDD
	}
	if off, ok := heapSlot.appendPayload([]byte{0xBB}); !ok || off != 16 {
		t.Fatalf("heap appendPayload 2 = (%d, %v), want (16, true)", off, ok)
	}
	for i := 1; i < 16; i++ {
		if heapSlot.payload[i] != 0 {
			t.Fatalf("heap payload gap byte at %d = %#x, want 0x00", i, heapSlot.payload[i])
		}
	}

	// 3. Decoupled UniformAlignment (Alignment=512, Reserved=256): uniforms pack at 256 B while pixels stay 512 B.
	sh.batchStart = 0
	sh.cursor = 0
	s.reset()
	uniforms := make([]uint32, InternalUniformDwords+4)
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 4, 4), IndexCount: 3}}
	if !s.encodeDrawTriangles(1, 1, [MaxSrcImages]uint32{}, 0, Blend{}, RenderState{}, regions, uniforms, graphicsdriver.UniformVersions{Internal: 1, User: 1}, 4) {
		t.Fatal("first decoupled uniform draw failed")
	}
	// Internal [0:288), user aligned to 256 -> [512:528).
	// Next draw with new user version aligns user to 256 -> [768:784), NOT 1024!
	if !s.encodeDrawTriangles(1, 1, [MaxSrcImages]uint32{}, 0, Blend{}, RenderState{}, regions, uniforms, graphicsdriver.UniformVersions{Internal: 1, User: 2}, 4) {
		t.Fatal("second decoupled uniform draw failed")
	}
	const recSz = int(unsafe.Sizeof(CmdDrawTriangles{}) + unsafe.Sizeof(DrawRegion{}))
	c1 := (*CmdDrawTriangles)(unsafe.Pointer(&s.cmdBytes()[recSz]))
	if c1.UserOffset != 768 {
		t.Fatalf("decoupled 256B uniform offset = %d, want 768", c1.UserOffset)
	}
	// Following pixel payload must still align to Alignment=512 -> 1024!
	if off, ok := s.appendPayload([]byte{1, 2, 3, 4}); !ok || off != 1024 {
		t.Fatalf("pixel offset after 256B uniforms = (%d, %v), want (1024, true)", off, ok)
	}

	// 4. Metal-style Alignment=16, Reserved=0: <=4 KiB user uniforms pack at 16 B, >4 KiB align to 256 B.
	_, metalBacking := allocAligned16(16384)
	var msh sharedUploadArena
	if !msh.set(UploadArena{
		StructSize: uint32(unsafe.Sizeof(UploadArena{})),
		ArenaID:    2,
		Ptr:        uintptr(unsafe.Pointer(&metalBacking[0])),
		Capacity:   uint64(len(metalBacking)),
		Alignment:  16,
		Flags:      ArenaFlagGPUMapped | ArenaFlagCoherent,
		Reserved:   0,
	}) {
		t.Fatal("metal sharedUploadArena.set failed")
	}
	var ms slot
	ms.init()
	ms.shared = &msh

	// Small user uniform (16 B <= 4096 B): immediately after 288 B internal at offset 288 (16 B aligned, NOT 256 B).
	if !ms.encodeDrawTriangles(1, 1, [MaxSrcImages]uint32{}, 0, Blend{}, RenderState{}, regions, uniforms, graphicsdriver.UniformVersions{Internal: 1, User: 1}, 4) {
		t.Fatal("small user uniform draw failed")
	}
	mc0 := (*CmdDrawTriangles)(unsafe.Pointer(&ms.cmdBytes()[0]))
	if mc0.InternalOffset != 0 || mc0.UserOffset != 288 {
		t.Fatalf("small uniform offsets = (%d, %d), want (0, 288)", mc0.InternalOffset, mc0.UserOffset)
	}

	// Large user uniform (1025 dwords = 4100 B > 4096 B): must align absolute offset to 256 B!
	const bigDwords = 1025
	bigUniforms := make([]uint32, InternalUniformDwords+bigDwords)
	if !ms.encodeDrawTriangles(1, 1, [MaxSrcImages]uint32{}, 0, Blend{}, RenderState{}, regions, bigUniforms, graphicsdriver.UniformVersions{Internal: 1, User: 2}, bigDwords) {
		t.Fatal("large user uniform draw failed")
	}
	mc1 := (*CmdDrawTriangles)(unsafe.Pointer(&ms.cmdBytes()[recSz]))
	// Cursor was 304 -> aligned to 256 = 512.
	if mc1.UserOffset != 512 || (msh.batchStart+int(mc1.UserOffset))%256 != 0 {
		t.Fatalf("large uniform UserOffset = %d (abs=%d), want 512 (256B aligned)", mc1.UserOffset, msh.batchStart+int(mc1.UserOffset))
	}

	// Verify drawUniformsNeed and canFitDrawUniforms account for 256 B alignment of >4 KiB user uniforms.
	wantNeed := uint64(512 + bigDwords*4) // Internal [0:288), user aligned to 256 -> [512:512+4100)
	if got := msh.drawUniformsNeed(bigDwords); got != wantNeed {
		t.Fatalf("drawUniformsNeed(%d) = %d, want %d", bigDwords, got, wantNeed)
	}
	msh.batchStart = len(msh.buf) - int(wantNeed)
	msh.cursor = msh.batchStart
	// Aligning batchStart to 256 makes exact capacity fit.
	msh.batchStart = alignUp(len(msh.buf)-int(wantNeed)-256, 256)
	msh.cursor = msh.batchStart
	if !msh.canFitDrawUniforms(bigDwords) {
		t.Fatal("canFitDrawUniforms returned false when exact aligned space is available")
	}
	msh.cursor = len(msh.buf) - int(wantNeed) + 1
	if msh.canFitDrawUniforms(bigDwords) {
		t.Fatal("canFitDrawUniforms returned true when space is insufficient")
	}
}

// Verification for [zig_bridge_core-O4]: rotating the shared arena in encodeSetVertices and
// encodeSetQuads reserves 64 KiB of uniform headroom (clamped to maxUploadArenaBytes / payloadLimit)
// so the immediately following DrawTriangles/DrawQuads fits in the same arena and batch without
// triggering a 0-draw FlushIntermediate or second rotation.
func TestGeometryRotationReservesUniformHeadroom(t *testing.T) {
	var (
		nextID        uint32
		acquiredSizes []uint64
		submitCalls   int
		backing       []byte
	)
	fnAcquire := purego.NewCallback(func(dev uintptr, minBytes uint64, out *UploadArena, errBuf *byte, errLen uintptr) uintptr {
		acquiredSizes = append(acquiredSizes, minBytes)
		nextID++
		capBytes := max(minBytes, uint64(4096))
		_, backing = allocAligned16(int(capBytes))
		*out = UploadArena{
			StructSize: uint32(unsafe.Sizeof(UploadArena{})),
			ArenaID:    nextID,
			Ptr:        uintptr(unsafe.Pointer(&backing[0])),
			Capacity:   capBytes,
			Alignment:  512,
			Flags:      ArenaFlagGPUMapped | ArenaFlagCoherent,
		}
		return uintptr(StatusOK)
	})
	fnSubmit := purego.NewCallback(func(dev, batch, mode uintptr, res *SubmitResult, errBuf *byte, errCap uintptr) uintptr {
		submitCalls++
		return uintptr(StatusOK)
	})

	g := &Graphics{
		dev: 1,
		caps: DriverCaps{
			Flags:               CapFlagSharedUploadArena | CapFlagInstancedQuads,
			MaxUploadArenaBytes: 1 << 20, // 1 MiB
			VertexAlignment:     16,
		},
		lib: &library{
			fnAcquireUploadArena: fnAcquire,
			fnSubmit:             fnSubmit,
		},
	}
	g.ring.init(2)
	g.ring.setShared(&g.shared)
	if !g.acquireSharedArena(0) {
		t.Fatal("initial acquireSharedArena failed")
	}

	dst := &Image{g: g, id: 1}
	sh := &Shader{g: g, id: 1}
	uniforms := make([]uint32, InternalUniformDwords)
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image

	// 1. SetVertices exceeding initial 4096 B arena requests need + 64 KiB, and DrawTriangles fits with 0 flushes.
	verts := make([]float32, 2048) // 8192 B
	idxs := make([]uint32, 512)    // 2048 B
	wantNeed, ok := sharedVerticesNeed(uint64(len(verts))*4, uint64(len(idxs))*4, 16)
	if !ok {
		t.Fatal("sharedVerticesNeed failed")
	}
	acquiredSizes = nil
	if err := g.SetVertices(verts, idxs); err != nil {
		t.Fatalf("SetVertices: %v", err)
	}
	if len(acquiredSizes) != 1 || acquiredSizes[0] != wantNeed+sharedGeometryUniformHeadroom {
		t.Fatalf("SetVertices acquiredSizes = %v, want [%d]", acquiredSizes, wantNeed+sharedGeometryUniformHeadroom)
	}
	if err := g.DrawTriangles(
		dst, srcs, sh,
		[]graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 3}},
		0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1},
	); err != nil {
		t.Fatalf("DrawTriangles after rotated SetVertices: %v", err)
	}
	if submitCalls != 0 || len(acquiredSizes) != 1 {
		t.Fatalf("DrawTriangles triggered spurious flush/rotation: submits=%d acquires=%d", submitCalls, len(acquiredSizes))
	}

	// 2. SetQuadInstances exceeding arena requests need + 64 KiB, and DrawQuads fits with 0 flushes.
	g.ring.cur().reset()
	if !g.acquireSharedArena(0) {
		t.Fatal("reset acquireSharedArena failed")
	}
	acquiredSizes = nil
	quads := make([]graphics.QuadInstance, 200) // 9600 B > 4096 B
	wantQuadNeed, ok := sharedQuadsNeed(uint64(len(quads))*uint64(graphics.QuadInstanceBytes), 16)
	if !ok {
		t.Fatal("sharedQuadsNeed failed")
	}
	if err := g.SetQuadInstances(quads); err != nil {
		t.Fatalf("SetQuadInstances: %v", err)
	}
	if len(acquiredSizes) != 1 || acquiredSizes[0] != wantQuadNeed+sharedGeometryUniformHeadroom {
		t.Fatalf("SetQuadInstances acquiredSizes = %v, want [%d]", acquiredSizes, wantQuadNeed+sharedGeometryUniformHeadroom)
	}
	if err := g.DrawQuads(
		dst, srcs, sh,
		[]graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 8, 8), QuadCount: 1}},
		0, graphicsdriver.BlendCopy, uniforms, graphicsdriver.UniformVersions{Internal: 1},
	); err != nil {
		t.Fatalf("DrawQuads after rotated SetQuadInstances: %v", err)
	}
	if submitCalls != 0 || len(acquiredSizes) != 1 {
		t.Fatalf("DrawQuads triggered spurious flush/rotation: submits=%d acquires=%d", submitCalls, len(acquiredSizes))
	}

	// 3. Headroom clamps cleanly to min(maxUploadArenaBytes, cur.payloadLimit()).
	cur := g.ring.cur()
	cur.maxPayload = 100 << 10 // 100 KiB
	if got := g.geometryArenaRequest(80<<10, cur); got != 100<<10 {
		t.Fatalf("geometryArenaRequest clamped to payloadLimit = %d, want %d", got, 100<<10)
	}
	cur.maxPayload = maxPayloadBytes
	if got := g.geometryArenaRequest((1<<20)-(16<<10), cur); got != 1<<20 {
		t.Fatalf("geometryArenaRequest clamped to maxUploadArenaBytes = %d, want %d", got, 1<<20)
	}
}
