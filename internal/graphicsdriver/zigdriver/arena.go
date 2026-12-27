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
	"fmt"
	"image"
	"math"
	"runtime"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
)

const (
	minCmdBytes           = 16 << 10             // 16 KiB
	minPayloadBytes       = 256 << 10            // 256 KiB
	maxPayloadBytes       = math.MaxUint32 &^ 15 // 16B-aligned uint32 payload upper bound
	inlineUniformMaxBytes = 4096                 // Metal setVertexBytes/setFragmentBytes inline limit
	largeUniformAlign     = 256                  // Constant-buffer offset alignment for >4 KiB shared user uniforms
)

func alignUp(n, align int) int {
	return (n + align - 1) &^ (align - 1)
}

func align16Up(n int) int {
	return alignUp(n, 16)
}

func alignUpU64(n, align uint64) (uint64, bool) {
	if align <= 1 {
		return n, true
	}
	rem := align - 1
	if n > math.MaxUint64-rem {
		return 0, false
	}
	return (n + rem) &^ rem, true
}

// sharedVerticesNeed computes the total aligned shared-arena bytes required for
// a vertex + index upload starting from an aligned offset.
func sharedVerticesNeed(vBytes, iBytes uint64, vAlign int) (uint64, bool) {
	if vAlign < 16 {
		vAlign = 16
	}
	iOff, ok := alignUpU64(vBytes, uint64(vAlign))
	if !ok || iOff > math.MaxUint64-iBytes {
		return 0, false
	}
	return iOff + iBytes, true
}

func nativeBytes(ptr uintptr, n int) []byte {
	base := *(*unsafe.Pointer)(unsafe.Pointer(&ptr))
	return unsafe.Slice((*byte)(base), n)
}

func allocAligned16(size int) (raw, aligned []byte) {
	if size <= 0 {
		return nil, nil
	}
	raw = make([]byte, size+15)
	addr := uintptr(unsafe.Pointer(&raw[0]))
	shift := int((16 - addr%16) % 16)
	aligned = raw[shift : shift+size]
	return raw, aligned
}

// sharedUploadArena tracks a driver-owned GPU-mapped upload buffer shared across
// batches on the render thread. Each submitted batch occupies a monotonic slice
// [batchStart:cursor] so subsequent batches never overwrite bytes already handed
// to the GPU until the backend rotates in an idle buffer via acquireUploadArena.
type sharedUploadArena struct {
	enabled       bool
	arenaID       uint32
	buf           []byte
	align         int // >= 16, power of 2 (pixel/general payload offset alignment)
	uniformAlign  int // >= 16, power of 2 (uniform offset alignment; defaults to align when UploadArena.Reserved == 0)
	rowPitchAlign int // 0 (tightly packed) or power of 2 (e.g. 256 on DX12)
	batchStart    int
	cursor        int
	flags         uint32
}

func (a *sharedUploadArena) set(ua UploadArena) bool {
	if ua.Ptr == 0 || ua.Capacity == 0 || ua.Ptr%16 != 0 || ua.ArenaID == 0 {
		return false
	}
	align := int(ua.Alignment)
	if align < 16 {
		align = 16
	}
	if align&(align-1) != 0 {
		align = recent.NextPowerOf2(align)
	}
	uniformAlign := align
	if ua.Reserved > 0 {
		if ua.Reserved > math.MaxUint16 {
			return false
		}
		uaAlign := int(ua.Reserved)
		if uaAlign < 16 {
			uaAlign = 16
		}
		if uaAlign&(uaAlign-1) != 0 {
			uaAlign = recent.NextPowerOf2(uaAlign)
		}
		uniformAlign = uaAlign
	}
	rowPitchAlign := int(ua.RowPitchAlignment)
	if rowPitchAlign <= 1 {
		rowPitchAlign = 0
	} else if rowPitchAlign > math.MaxUint16 || rowPitchAlign&(rowPitchAlign-1) != 0 {
		return false
	}
	capBytes := ua.Capacity
	if capBytes > uint64(maxPayloadBytes) {
		capBytes = uint64(maxPayloadBytes)
	}
	a.buf = nativeBytes(ua.Ptr, int(capBytes))
	a.arenaID = ua.ArenaID
	a.align = align
	a.uniformAlign = uniformAlign
	a.rowPitchAlign = rowPitchAlign
	a.batchStart = 0
	a.cursor = 0
	a.flags = ua.Flags
	a.enabled = true
	return true
}

func (a *sharedUploadArena) clear() {
	a.enabled = false
	a.arenaID = 0
	a.buf = nil
	a.align = 0
	a.uniformAlign = 0
	a.rowPitchAlign = 0
	a.batchStart = 0
	a.cursor = 0
	a.flags = 0
}

func pitchedRegionLen(r image.Rectangle, bpp, pitchAlign int) int {
	dx, dy := r.Dx(), r.Dy()
	if dx <= 0 || dy <= 0 {
		return 0
	}
	rowBytes := dx * bpp
	if pitchAlign <= 1 {
		return rowBytes * dy
	}
	pitch := alignUp(rowBytes, pitchAlign)
	return pitch*(dy-1) + rowBytes
}

func (a *sharedUploadArena) alignment() int {
	if a.align >= 16 {
		return a.align
	}
	return 16
}

func (a *sharedUploadArena) uniformAlignment() int {
	if a.uniformAlign >= 16 {
		return a.uniformAlign
	}
	return a.alignment()
}

// userUniformAlignment returns the offset alignment for user uniforms in the shared arena.
// User uniforms larger than 4 KiB align to at least 256 B so Metal's zero-copy bindUserUniforms
// path hits 100% without wasting alignment padding on <=4 KiB inline uniforms.
func (a *sharedUploadArena) userUniformAlignment(userBytes int) int {
	align := a.uniformAlignment()
	if userBytes > inlineUniformMaxBytes && align < largeUniformAlign {
		return largeUniformAlign
	}
	return align
}

func (a *sharedUploadArena) advanceBatch() {
	if !a.enabled {
		return
	}
	next := alignUp(a.cursor, a.alignment())
	if next < a.cursor || next > len(a.buf) {
		next = len(a.buf)
	}
	a.batchStart = next
	a.cursor = next
}

// payloadCursor simulates payload reservations without writing anything, so
// an encoder can check that everything it needs fits before it emits a
// command. It applies the alignment and bounds rules appendPayload writes by.
type payloadCursor struct {
	pos   int // next free byte in the arena
	base  int // where this batch's payload starts; payload offsets are relative to it
	align int
	cap   int // bytes the arena can hold
	limit int // most payload bytes one batch may span
}

// reserveAligned claims n bytes at the next position aligned to align and
// reports whether they fit. The cursor is left unchanged when they do not.
func (c *payloadCursor) reserveAligned(n, align int) bool {
	if align < 16 {
		align = 16
	}
	off := alignUp(c.pos, align)
	if n < 0 || off < c.pos || off > c.cap || n > c.cap-off {
		return false
	}
	rel := off - c.base
	if rel < 0 || rel > c.limit || n > c.limit-rel {
		return false
	}
	c.pos = off + n
	return true
}

// reserve claims n bytes at the next aligned position and reports whether
// they fit. The cursor is left unchanged when they do not.
func (c *payloadCursor) reserve(n int) bool {
	return c.reserveAligned(n, c.align)
}

// arenaCursor simulates reservations against the bytes left in the arena
// alone, with no per-batch limit.
func (a *sharedUploadArena) arenaCursor() payloadCursor {
	return payloadCursor{pos: a.cursor, align: a.alignment(), cap: len(a.buf), limit: math.MaxInt}
}

func (a *sharedUploadArena) canFit(n uint64) bool {
	if !a.enabled || n > math.MaxInt {
		return false
	}
	c := a.arenaCursor()
	return c.reserve(int(n))
}

func (a *sharedUploadArena) canFitWritePixels(args []graphicsdriver.PixelsArgs, bpp int) bool {
	if !a.enabled {
		return false
	}
	c := a.arenaCursor()
	for _, arg := range args {
		n := len(arg.Pixels)
		if a.rowPitchAlign > 1 {
			n = pitchedRegionLen(arg.Region, bpp, a.rowPitchAlign)
		}
		if !c.reserve(n) {
			return false
		}
	}
	return true
}

func (a *sharedUploadArena) writePixelsNeed(args []graphicsdriver.PixelsArgs, bpp int) (uint64, bool) {
	align := uint64(a.alignment())
	var total uint64
	for _, arg := range args {
		off := (total + align - 1) &^ (align - 1)
		if off < total {
			return 0, false
		}
		rawN := len(arg.Pixels)
		if a.rowPitchAlign > 1 {
			rawN = pitchedRegionLen(arg.Region, bpp, a.rowPitchAlign)
		}
		n := uint64(rawN)
		if off > math.MaxUint64-n {
			return 0, false
		}
		total = off + n
	}
	return total, true
}

func (a *sharedUploadArena) canFitDrawUniforms(userDwords uint32) bool {
	if !a.enabled {
		return false
	}
	c := a.arenaCursor()
	if !c.reserveAligned(int(InternalUniformBytes), a.uniformAlignment()) {
		return false
	}
	if userDwords > 0 {
		userBytes := int(userDwords) * 4
		if !c.reserveAligned(userBytes, a.userUniformAlignment(userBytes)) {
			return false
		}
	}
	return true
}

func (a *sharedUploadArena) drawUniformsNeed(userDwords uint32) uint64 {
	total := uint64(InternalUniformBytes)
	if userDwords > 0 {
		userBytes := uint64(userDwords) * 4
		align := uint64(a.userUniformAlignment(int(userBytes)))
		off := (total + align - 1) &^ (align - 1)
		total = off + userBytes
	}
	return total
}

// slot is one linear command + payload arena in the submission ring.
type slot struct {
	cmds     []uint64 // 8B-aligned backing store; byte capacity = len(cmds) * 8
	cmdLen   int      // bytes written into cmds (always a multiple of 8)
	cmdCount uint32

	shared      *sharedUploadArena
	usingShared bool // true while current batch has written into shared.buf
	forceHeap   bool // true while current batch falls back to Go heap payload

	payRaw  []byte // cap + 15 raw backing allocation (lazily allocated)
	payload []byte // 16B-aligned view into payRaw
	payLen  int

	pinner   runtime.Pinner // pins borrowed HOST_PTR vertex/index slices across the native submit call
	pinCount int            // number of pinned vertex/index slices in this batch

	// createdImages tracks uncommitted *Image objects encoded in this slot's
	// OP_NEW_IMAGE / OP_NEW_SCREEN_IMAGE records so a failed batch can
	// invalidate them in lockstep with the Zig replayer's HandleUndo rollback.
	createdImages []*Image

	// damageSurfaces tracks surfaces whose OP_SET_DAMAGE was encoded in this slot
	// so a failed batch restores their damageDirty flag for the next Begin().
	damageSurfaces []*Surface

	lastInternalVer uint64
	lastUserVer     uint64
	lastInternalOff uint32
	lastUserOff     uint32

	frameMaxCmd int
	frameMaxPay int
	cmdPeak     recent.Peak
	payPeak     recent.Peak
	seq         uint64

	// maxPayload overrides maxPayloadBytes in tests to exercise overflow flushing.
	maxPayload int
}

func (s *slot) init() {
	s.cmds = make([]uint64, minCmdBytes/8)
	s.payRaw = nil
	s.payload = nil
	s.maxPayload = maxPayloadBytes
}

func (s *slot) useShared() bool {
	if s.shared == nil || !s.shared.enabled {
		return false
	}
	if s.usingShared {
		return true
	}
	return s.payLen == 0 && !s.forceHeap
}

func (s *slot) payloadLimit() int {
	if s.maxPayload > 0 {
		return s.maxPayload
	}
	return maxPayloadBytes
}

func (s *slot) cmdCapBytes() int {
	return len(s.cmds) * 8
}

func (s *slot) cmdBytes() []byte {
	if len(s.cmds) == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&s.cmds[0])), len(s.cmds)*8)
}

func (s *slot) appendCmd(size int) []byte {
	if size < int(unsafe.Sizeof(CmdHeader{})) || size%8 != 0 {
		panic("zigdriver: command record size must be a positive multiple of 8")
	}
	need := s.cmdLen + size
	if need > s.cmdCapBytes() {
		newCap := recent.NextPowerOf2(max(need, minCmdBytes))
		newCap = (newCap + 7) &^ 7
		newCmds := make([]uint64, newCap/8)
		copy(newCmds, s.cmds[:s.cmdLen/8])
		s.cmds = newCmds
	}
	dst := s.cmdBytes()[s.cmdLen : s.cmdLen+size]
	s.cmdLen += size
	s.cmdCount++
	return dst
}

// payloadCursor returns a cursor at the slot's current payload position, in
// the shared upload arena when the slot is using it and the heap arena otherwise.
func (s *slot) payloadCursor() payloadCursor {
	limit := s.payloadLimit()
	if s.useShared() {
		sh := s.shared
		return payloadCursor{pos: sh.cursor, base: sh.batchStart, align: sh.alignment(), cap: len(sh.buf), limit: limit}
	}
	return payloadCursor{pos: s.payLen, align: 16, cap: limit, limit: limit}
}

func (s *slot) canAppendPayload(n int) bool {
	c := s.payloadCursor()
	return c.reserve(n)
}

func (s *slot) canAppendPayloadAligned(n, align int) bool {
	c := s.payloadCursor()
	return c.reserveAligned(n, align)
}

func (s *slot) internalUniformAlign() int {
	if s.useShared() {
		return s.shared.uniformAlignment()
	}
	return 16
}

func (s *slot) userUniformAlign(userBytes int) int {
	if s.useShared() {
		return s.shared.userUniformAlignment(userBytes)
	}
	return 16
}

func (s *slot) appendPayload(b []byte) (uint32, bool) {
	align := 16
	if s.useShared() {
		align = s.shared.alignment()
	}
	return s.appendPayloadAligned(b, align)
}

func (s *slot) appendPayloadAligned(b []byte, align int) (uint32, bool) {
	if !s.canAppendPayloadAligned(len(b), align) {
		return 0, false
	}
	if s.useShared() {
		sh := s.shared
		if align < 16 {
			align = 16
		}
		absOff := alignUp(sh.cursor, align)
		end := absOff + len(b)
		copy(sh.buf[absOff:end], b)
		sh.cursor = end
		s.usingShared = true
		s.payLen = end - sh.batchStart
		return uint32(absOff - sh.batchStart), true
	}
	off := align16Up(s.payLen)
	end := off + len(b)
	if end > len(s.payload) {
		limit := s.payloadLimit()
		newCap := recent.NextPowerOf2(max(end, minPayloadBytes))
		if newCap > limit {
			newCap = limit
		}
		raw, aligned := allocAligned16(newCap)
		copy(aligned, s.payload[:s.payLen])
		s.payRaw, s.payload = raw, aligned
	}
	if off > s.payLen {
		clear(s.payload[s.payLen:off])
	}
	copy(s.payload[off:end], b)
	s.payLen = end
	return uint32(off), true
}

func (s *slot) appendPayloadUint32sAligned(u []uint32, align int) (uint32, bool) {
	if len(u) == 0 {
		return s.appendPayloadAligned(nil, align)
	}
	b := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(u))), len(u)*4)
	return s.appendPayloadAligned(b, align)
}

// appendPitchedPixels writes a pixel rectangle into the shared upload arena
// with each row aligned to pitchAlign bytes (last row unpadded).
func (s *slot) appendPitchedPixels(src []byte, r image.Rectangle, bpp, pitchAlign int) (uint32, uint32, bool) {
	dx, dy := r.Dx(), r.Dy()
	if dx <= 0 || dy <= 0 {
		off, ok := s.appendPayload(nil)
		return off, 0, ok
	}
	rowBytes := dx * bpp
	pitch := alignUp(rowBytes, pitchAlign)
	if pitch == rowBytes {
		off, ok := s.appendPayload(src)
		return off, uint32(len(src)), ok
	}
	totalLen := pitch*(dy-1) + rowBytes
	if !s.canAppendPayload(totalLen) {
		return 0, 0, false
	}
	sh := s.shared
	absOff := alignUp(sh.cursor, sh.alignment())
	end := absOff + totalLen
	dst := sh.buf[absOff:end]
	for row := range dy {
		dstOff := row * pitch
		srcOff := row * rowBytes
		copy(dst[dstOff:dstOff+rowBytes], src[srcOff:srcOff+rowBytes])
	}
	sh.cursor = end
	s.usingShared = true
	s.payLen = end - sh.batchStart
	return uint32(absOff - sh.batchStart), uint32(totalLen), true
}

func (s *slot) reset() {
	s.cmdLen = 0
	s.cmdCount = 0
	s.payLen = 0
	s.usingShared = false
	s.forceHeap = false
	if s.pinCount > 0 {
		s.pinner.Unpin()
		s.pinCount = 0
	}
	if len(s.createdImages) > 0 {
		clear(s.createdImages)
		s.createdImages = s.createdImages[:0]
	}
	if len(s.damageSurfaces) > 0 {
		clear(s.damageSurfaces)
		s.damageSurfaces = s.damageSurfaces[:0]
	}
	s.lastInternalVer = 0
	s.lastUserVer = 0
	s.lastInternalOff = 0
	s.lastUserOff = 0
	s.seq++
}

func (s *slot) shrink(usedCmds, usedPay int) {
	curCmdCap := s.cmdCapBytes()
	wantCmdCap := s.cmdPeak.Capacity(curCmdCap, usedCmds, minCmdBytes)
	wantCmdCap = (wantCmdCap + 7) &^ 7
	if wantCmdCap < curCmdCap {
		s.cmds = make([]uint64, wantCmdCap/8)
	}

	curPayCap := len(s.payload)
	if curPayCap > 0 {
		wantPayCap := s.payPeak.Capacity(curPayCap, usedPay, minPayloadBytes)
		if limit := s.payloadLimit(); wantPayCap > limit {
			wantPayCap = limit
		}
		if wantPayCap < curPayCap {
			s.payRaw, s.payload = allocAligned16(wantPayCap)
		}
	}
}

func (s *slot) fillBatch(dst *Batch) {
	var cmdsPtr uintptr
	if s.cmdLen > 0 {
		cmdsPtr = uintptr(unsafe.Pointer(&s.cmds[0]))
	}
	var payPtr uintptr
	var payLen uint64
	if s.usingShared {
		sh := s.shared
		n := sh.cursor - sh.batchStart
		if n > 0 {
			payPtr = uintptr(unsafe.Pointer(&sh.buf[sh.batchStart]))
			payLen = uint64(n)
		}
	} else if s.payLen > 0 {
		payPtr = uintptr(unsafe.Pointer(&s.payload[0]))
		payLen = uint64(s.payLen)
	}
	*dst = Batch{
		StructSize: uint32(unsafe.Sizeof(Batch{})),
		CmdCount:   s.cmdCount,
		Cmds:       cmdsPtr,
		CmdsLen:    uint64(s.cmdLen),
		Payload:    payPtr,
		PayloadLen: payLen,
		Sequence:   s.seq,
	}
}

// encodeSetVerticesShared copies vertices and indices directly into the active
// shared upload arena with zero runtime.Pinner calls and emits OP_SET_VERTICES
// with VerticesFlagSharedArena. Both vertex and index bounds/alignments are
// pre-checked before any mutation; returns false without mutating the slot if
// the shared arena is unavailable or cannot fit both slices.
func (s *slot) encodeSetVerticesShared(vertices []float32, indices []uint32, vAlign int) bool {
	if !s.useShared() {
		return false
	}
	if len(vertices) == 0 || len(indices) == 0 {
		return true
	}
	vBytesU64 := uint64(len(vertices)) * 4
	iBytesU64 := uint64(len(indices)) * 4
	if vBytesU64 > math.MaxUint32 || iBytesU64 > math.MaxUint32 {
		return false
	}
	vBytes := int(vBytesU64)
	iBytes := int(iBytesU64)
	if vAlign < 16 {
		vAlign = 16
	}

	sh := s.shared
	vOff := alignUp(sh.cursor, vAlign)
	if vOff < sh.cursor || vOff > len(sh.buf) || vBytes > len(sh.buf)-vOff {
		return false
	}
	vEnd := vOff + vBytes
	iOff := alignUp(vEnd, vAlign)
	if iOff < vEnd || iOff > len(sh.buf) || iBytes > len(sh.buf)-iOff {
		return false
	}
	iEnd := iOff + iBytes
	if iEnd-sh.batchStart > s.payloadLimit() || uint64(iEnd) > math.MaxUint32 {
		return false
	}

	vSrc := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(vertices))), vBytes)
	copy(sh.buf[vOff:vEnd], vSrc)
	iSrc := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(indices))), iBytes)
	copy(sh.buf[iOff:iEnd], iSrc)

	sh.cursor = iEnd
	s.usingShared = true
	s.payLen = iEnd - sh.batchStart

	const sz = int(unsafe.Sizeof(CmdSetVertices{}))
	buf := s.appendCmd(sz)
	cmd := (*CmdSetVertices)(unsafe.Pointer(&buf[0]))
	*cmd = CmdSetVertices{
		Hdr: CmdHeader{
			Op:    OpSetVertices,
			Flags: VerticesFlagSharedArena,
			Size:  uint32(sz),
		},
		VertexFloatCount: uint32(len(vertices)),
		IndexCount:       uint32(len(indices)),
	}
	*cmd.Shared() = VerticesShared{
		ArenaID: sh.arenaID,
		VOffset: uint32(vOff),
		VBytes:  uint32(vBytes),
		IOffset: uint32(iOff),
		IBytes:  uint32(iBytes),
	}
	return true
}

func validateSetVerticesLen(vertexFloats, indexCount int) error {
	if vertexFloats < 0 || indexCount < 0 || uint64(vertexFloats)*4 > math.MaxUint32 || uint64(indexCount)*4 > math.MaxUint32 {
		return fmt.Errorf("%w: SetVertices byte length exceeds uint32 limit (vertices=%d floats, indices=%d)", ErrInvalidArgument, vertexFloats, indexCount)
	}
	return nil
}

// encodeSetVerticesHost pins vertices and indices and emits OP_SET_VERTICES in
// HOST_PTR mode so the native driver copies them directly once without an extra
// Go-heap intermediate copy.
func (s *slot) encodeSetVerticesHost(vertices []float32, indices []uint32) error {
	if err := validateSetVerticesLen(len(vertices), len(indices)); err != nil {
		return err
	}
	var vPtr, iPtr uintptr
	if len(vertices) > 0 {
		s.pinner.Pin(&vertices[0])
		s.pinCount++
		vPtr = uintptr(unsafe.Pointer(&vertices[0]))
	}
	if len(indices) > 0 {
		s.pinner.Pin(&indices[0])
		s.pinCount++
		iPtr = uintptr(unsafe.Pointer(&indices[0]))
	}
	const sz = int(unsafe.Sizeof(CmdSetVertices{}))
	buf := s.appendCmd(sz)
	cmd := (*CmdSetVertices)(unsafe.Pointer(&buf[0]))
	*cmd = CmdSetVertices{
		Hdr: CmdHeader{
			Op:   OpSetVertices,
			Size: uint32(sz),
		},
		VertexFloatCount: uint32(len(vertices)),
		IndexCount:       uint32(len(indices)),
	}
	*cmd.Host() = VerticesHost{
		Vertices: vPtr,
		Indices:  iPtr,
	}
	return nil
}

func validateSetQuadsLen(quadCount int) error {
	if quadCount < 0 || uint64(quadCount)*uint64(graphics.QuadInstanceBytes) > math.MaxUint32 {
		return fmt.Errorf("%w: SetQuadInstances byte length exceeds uint32 limit (quads=%d)", ErrInvalidArgument, quadCount)
	}
	return nil
}

func sharedQuadsNeed(qBytes uint64, vAlign int) (uint64, bool) {
	if vAlign < 16 {
		vAlign = 16
	}
	a := uint64(vAlign)
	if qBytes > math.MaxUint64-a {
		return 0, false
	}
	return qBytes + a, true
}

func (s *slot) encodeSetQuadsShared(quads []graphics.QuadInstance, vAlign int) bool {
	if !s.useShared() {
		return false
	}
	if len(quads) == 0 {
		return true
	}
	qBytesU64 := uint64(len(quads)) * uint64(graphics.QuadInstanceBytes)
	if qBytesU64 > math.MaxUint32 {
		return false
	}
	qBytes := int(qBytesU64)
	if vAlign < 16 {
		vAlign = 16
	}

	sh := s.shared
	qOff := alignUp(sh.cursor, vAlign)
	if qOff < sh.cursor || qOff > len(sh.buf) || qBytes > len(sh.buf)-qOff {
		return false
	}
	qEnd := qOff + qBytes
	if qEnd-sh.batchStart > s.payloadLimit() || uint64(qEnd) > math.MaxUint32 {
		return false
	}

	qSrc := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(quads))), qBytes)
	copy(sh.buf[qOff:qEnd], qSrc)

	sh.cursor = qEnd
	s.usingShared = true
	s.payLen = qEnd - sh.batchStart

	const sz = int(unsafe.Sizeof(CmdSetQuads{}))
	buf := s.appendCmd(sz)
	cmd := (*CmdSetQuads)(unsafe.Pointer(&buf[0]))
	*cmd = CmdSetQuads{
		Hdr: CmdHeader{
			Op:    OpSetQuads,
			Flags: QuadsFlagSharedArena,
			Size:  uint32(sz),
		},
		QuadCount: uint32(len(quads)),
	}
	*cmd.Shared() = QuadsShared{
		ArenaID: sh.arenaID,
		Offset:  uint32(qOff),
		Bytes:   uint32(qBytes),
	}
	return true
}

func (s *slot) encodeSetQuadsHost(quads []graphics.QuadInstance) error {
	if err := validateSetQuadsLen(len(quads)); err != nil {
		return err
	}
	var qPtr uintptr
	if len(quads) > 0 {
		s.pinner.Pin(&quads[0])
		s.pinCount++
		qPtr = uintptr(unsafe.Pointer(&quads[0]))
	}
	const sz = int(unsafe.Sizeof(CmdSetQuads{}))
	buf := s.appendCmd(sz)
	cmd := (*CmdSetQuads)(unsafe.Pointer(&buf[0]))
	*cmd = CmdSetQuads{
		Hdr: CmdHeader{
			Op:   OpSetQuads,
			Size: uint32(sz),
		},
		QuadCount: uint32(len(quads)),
	}
	*cmd.Host() = QuadsHost{
		Quads: qPtr,
	}
	return nil
}

func (s *slot) encodeNewImage(id, width, height, internalW, internalH uint32, format uint16, flags uint8) {
	const sz = int(unsafe.Sizeof(CmdNewImage{}))
	buf := s.appendCmd(sz)
	*(*CmdNewImage)(unsafe.Pointer(&buf[0])) = CmdNewImage{
		Hdr: CmdHeader{
			Op:    OpNewImage,
			Flags: flags,
			Aux:   format,
			Size:  uint32(sz),
		},
		ID:             id,
		Width:          width,
		Height:         height,
		InternalWidth:  internalW,
		InternalHeight: internalH,
	}
}

func (s *slot) encodeNewScreenImage(id uint32, surfaceHandle uint64, width, height uint32) {
	const sz = int(unsafe.Sizeof(CmdNewScreenImage{}))
	buf := s.appendCmd(sz)
	*(*CmdNewScreenImage)(unsafe.Pointer(&buf[0])) = CmdNewScreenImage{
		Hdr: CmdHeader{
			Op:   OpNewScreenImage,
			Size: uint32(sz),
		},
		SurfaceHandle: surfaceHandle,
		ID:            id,
		Width:         width,
		Height:        height,
	}
}

func (s *slot) encodeDisposeImage(id uint32) {
	const sz = int(unsafe.Sizeof(CmdDisposeImage{}))
	buf := s.appendCmd(sz)
	*(*CmdDisposeImage)(unsafe.Pointer(&buf[0])) = CmdDisposeImage{
		Hdr: CmdHeader{
			Op:   OpDisposeImage,
			Size: uint32(sz),
		},
		ID: id,
	}
}

func (s *slot) encodeDisposeShader(id uint32) {
	const sz = int(unsafe.Sizeof(CmdDisposeShader{}))
	buf := s.appendCmd(sz)
	*(*CmdDisposeShader)(unsafe.Pointer(&buf[0])) = CmdDisposeShader{
		Hdr: CmdHeader{
			Op:   OpDisposeShader,
			Size: uint32(sz),
		},
		ID: id,
	}
}

func (s *slot) encodeDisposeSurface(surfaceHandle uint64) {
	const sz = int(unsafe.Sizeof(CmdDisposeSurface{}))
	buf := s.appendCmd(sz)
	*(*CmdDisposeSurface)(unsafe.Pointer(&buf[0])) = CmdDisposeSurface{
		Hdr: CmdHeader{
			Op:   OpDisposeSurface,
			Size: uint32(sz),
		},
		SurfaceHandle: surfaceHandle,
	}
}

// encodeWritePixels writes OP_WRITE_PIXELS and copies all region pixel buffers into payload.
// When writing into a shared arena that requests a row-pitch alignment, rows are laid out
// at that pitch and CmdHeader.Aux records the pitch alignment.
// Returns false without mutating the slot if payload capacity would exceed the slot limit.
func (s *slot) encodeWritePixels(imageID uint32, bpp int, args []graphicsdriver.PixelsArgs) bool {
	if len(args) == 0 {
		return true
	}
	pitchAlign := 0
	if s.useShared() && s.shared.rowPitchAlign > 1 {
		pitchAlign = s.shared.rowPitchAlign
	}
	// Pre-flight payload fit check so partial state is never written on overflow.
	fit := s.payloadCursor()
	for _, a := range args {
		n := len(a.Pixels)
		if pitchAlign > 1 {
			n = pitchedRegionLen(a.Region, bpp, pitchAlign)
		}
		if !fit.reserve(n) {
			return false
		}
	}

	const hdrSz = int(unsafe.Sizeof(CmdWritePixels{}))
	const regSz = int(unsafe.Sizeof(PixelsRegion{}))
	totalSz := hdrSz + len(args)*regSz
	buf := s.appendCmd(totalSz)
	*(*CmdWritePixels)(unsafe.Pointer(&buf[0])) = CmdWritePixels{
		Hdr: CmdHeader{
			Op:   OpWritePixels,
			Aux:  uint16(pitchAlign),
			Size: uint32(totalSz),
		},
		ImageID: imageID,
		Count:   uint32(len(args)),
	}
	regs := unsafe.Slice((*PixelsRegion)(unsafe.Pointer(&buf[hdrSz])), len(args))
	for i, a := range args {
		var off, payLen uint32
		var ok bool
		if pitchAlign > 1 {
			off, payLen, ok = s.appendPitchedPixels(a.Pixels, a.Region, bpp, pitchAlign)
		} else {
			off, ok = s.appendPayload(a.Pixels)
			payLen = uint32(len(a.Pixels))
		}
		if !ok {
			panic("zigdriver: payload pre-flight check failed unexpectedly")
		}
		regs[i] = PixelsRegion{
			Rect: Rect{
				X0: int32(a.Region.Min.X),
				Y0: int32(a.Region.Min.Y),
				X1: int32(a.Region.Max.X),
				Y1: int32(a.Region.Max.Y),
			},
			PayloadOffset: off,
			PayloadLen:    payLen,
		}
	}
	return true
}

// encodeDrawTriangles writes OP_DRAW_TRIANGLES with per-batch uniform payload deduplication.
// Returns false without mutating the slot if payload capacity would exceed the slot limit.
func (s *slot) encodeDrawTriangles(
	dstID, shaderID uint32,
	srcIDs [MaxSrcImages]uint32,
	indexOffset uint32,
	blend Blend,
	renderState RenderState,
	regions []graphicsdriver.DstRegion,
	uniforms []uint32,
	versions graphicsdriver.UniformVersions,
	userDwords uint32,
) bool {
	needInternal := s.lastInternalVer != versions.Internal
	needUser := userDwords > 0 && s.lastUserVer != versions.User
	internalAlign := s.internalUniformAlign()
	userBytes := int(userDwords) * 4
	userAlign := s.userUniformAlign(userBytes)

	// Pre-flight payload fit check.
	fit := s.payloadCursor()
	if needInternal && !fit.reserveAligned(int(InternalUniformBytes), internalAlign) {
		return false
	}
	if needUser && !fit.reserveAligned(userBytes, userAlign) {
		return false
	}

	internalOff := s.lastInternalOff
	if needInternal {
		off, ok := s.appendPayloadUint32sAligned(uniforms[:InternalUniformDwords], internalAlign)
		if !ok {
			panic("zigdriver: internal uniform payload pre-flight check failed")
		}
		internalOff = off
		s.lastInternalVer = versions.Internal
		s.lastInternalOff = off
	}

	var userOff uint32
	var userVer uint64
	if userDwords > 0 {
		userVer = versions.User
		if needUser {
			off, ok := s.appendPayloadUint32sAligned(uniforms[InternalUniformDwords:InternalUniformDwords+userDwords], userAlign)
			if !ok {
				panic("zigdriver: user uniform payload pre-flight check failed")
			}
			userOff = off
			s.lastUserVer = versions.User
			s.lastUserOff = off
		} else {
			userOff = s.lastUserOff
		}
	}

	const hdrSz = int(unsafe.Sizeof(CmdDrawTriangles{}))
	const regSz = int(unsafe.Sizeof(DrawRegion{}))
	totalSz := hdrSz + len(regions)*regSz
	buf := s.appendCmd(totalSz)
	*(*CmdDrawTriangles)(unsafe.Pointer(&buf[0])) = CmdDrawTriangles{
		Hdr: CmdHeader{
			Op:   OpDrawTriangles,
			Size: uint32(totalSz),
		},
		DstID:           dstID,
		ShaderID:        shaderID,
		SrcIDs:          srcIDs,
		IndexOffset:     indexOffset,
		RegionCount:     uint32(len(regions)),
		Blend:           blend,
		InternalVersion: versions.Internal,
		UserVersion:     userVer,
		InternalOffset:  internalOff,
		UserOffset:      userOff,
		UserDwords:      userDwords,
		RenderState:     renderState,
	}
	if len(regions) > 0 {
		regs := unsafe.Slice((*DrawRegion)(unsafe.Pointer(&buf[hdrSz])), len(regions))
		for i, r := range regions {
			regs[i] = DrawRegion{
				Rect: Rect{
					X0: int32(r.Region.Min.X),
					Y0: int32(r.Region.Min.Y),
					X1: int32(r.Region.Max.X),
					Y1: int32(r.Region.Max.Y),
				},
				IndexCount: uint32(r.IndexCount),
			}
		}
	}
	return true
}

func (s *slot) encodeDrawQuads(
	dstID, shaderID uint32,
	srcIDs [MaxSrcImages]uint32,
	quadOffset uint32,
	blend Blend,
	regions []graphicsdriver.QuadDstRegion,
	uniforms []uint32,
	versions graphicsdriver.UniformVersions,
	userDwords uint32,
) bool {
	needInternal := s.lastInternalVer != versions.Internal
	needUser := userDwords > 0 && s.lastUserVer != versions.User
	internalAlign := s.internalUniformAlign()
	userBytes := int(userDwords) * 4
	userAlign := s.userUniformAlign(userBytes)

	fit := s.payloadCursor()
	if needInternal && !fit.reserveAligned(int(InternalUniformBytes), internalAlign) {
		return false
	}
	if needUser && !fit.reserveAligned(userBytes, userAlign) {
		return false
	}

	internalOff := s.lastInternalOff
	if needInternal {
		off, ok := s.appendPayloadUint32sAligned(uniforms[:InternalUniformDwords], internalAlign)
		if !ok {
			panic("zigdriver: internal uniform payload pre-flight check failed")
		}
		internalOff = off
		s.lastInternalVer = versions.Internal
		s.lastInternalOff = off
	}

	var userOff uint32
	var userVer uint64
	if userDwords > 0 {
		userVer = versions.User
		if needUser {
			off, ok := s.appendPayloadUint32sAligned(uniforms[InternalUniformDwords:InternalUniformDwords+userDwords], userAlign)
			if !ok {
				panic("zigdriver: user uniform payload pre-flight check failed")
			}
			userOff = off
			s.lastUserVer = versions.User
			s.lastUserOff = off
		} else {
			userOff = s.lastUserOff
		}
	}

	const hdrSz = int(unsafe.Sizeof(CmdDrawTriangles{}))
	const regSz = int(unsafe.Sizeof(DrawRegion{}))
	totalSz := hdrSz + len(regions)*regSz
	buf := s.appendCmd(totalSz)
	*(*CmdDrawTriangles)(unsafe.Pointer(&buf[0])) = CmdDrawTriangles{
		Hdr: CmdHeader{
			Op:   OpDrawQuads,
			Size: uint32(totalSz),
		},
		DstID:           dstID,
		ShaderID:        shaderID,
		SrcIDs:          srcIDs,
		IndexOffset:     quadOffset,
		RegionCount:     uint32(len(regions)),
		Blend:           blend,
		InternalVersion: versions.Internal,
		UserVersion:     userVer,
		InternalOffset:  internalOff,
		UserOffset:      userOff,
		UserDwords:      userDwords,
	}
	if len(regions) > 0 {
		regs := unsafe.Slice((*DrawRegion)(unsafe.Pointer(&buf[hdrSz])), len(regions))
		for i, r := range regions {
			regs[i] = DrawRegion{
				Rect: Rect{
					X0: int32(r.Region.Min.X),
					Y0: int32(r.Region.Min.Y),
					X1: int32(r.Region.Max.X),
					Y1: int32(r.Region.Max.Y),
				},
				IndexCount: uint32(r.QuadCount),
			}
		}
	}
	return true
}

func (s *slot) encodeSetDamage(surfaceHandle uint64, rects []image.Rectangle) {
	const hdrSz = int(unsafe.Sizeof(CmdSetDamage{}))
	if rects == nil {
		buf := s.appendCmd(hdrSz)
		*(*CmdSetDamage)(unsafe.Pointer(&buf[0])) = CmdSetDamage{
			Hdr: CmdHeader{
				Op:   OpSetDamage,
				Size: uint32(hdrSz),
			},
			SurfaceHandle: surfaceHandle,
			Count:         DamageFull,
		}
		return
	}

	const rectSz = int(unsafe.Sizeof(Rect{}))
	totalSz := hdrSz + len(rects)*rectSz
	buf := s.appendCmd(totalSz)
	*(*CmdSetDamage)(unsafe.Pointer(&buf[0])) = CmdSetDamage{
		Hdr: CmdHeader{
			Op:   OpSetDamage,
			Size: uint32(totalSz),
		},
		SurfaceHandle: surfaceHandle,
		Count:         uint32(len(rects)),
	}
	if len(rects) > 0 {
		dst := unsafe.Slice((*Rect)(unsafe.Pointer(&buf[hdrSz])), len(rects))
		for i, r := range rects {
			dst[i] = Rect{
				X0: int32(r.Min.X),
				Y0: int32(r.Min.Y),
				X1: int32(r.Max.X),
				Y1: int32(r.Max.Y),
			}
		}
	}
}

func (s *slot) encodeClearDepth(imageID uint32, depth float32, r image.Rectangle) {
	const sz = int(unsafe.Sizeof(CmdClearDepth{}))
	buf := s.appendCmd(sz)
	*(*CmdClearDepth)(unsafe.Pointer(&buf[0])) = CmdClearDepth{
		Hdr: CmdHeader{
			Op:   OpClearDepth,
			Size: uint32(sz),
		},
		ImageID: imageID,
		Depth:   depth,
		Rect: Rect{
			X0: int32(r.Min.X),
			Y0: int32(r.Min.Y),
			X1: int32(r.Max.X),
			Y1: int32(r.Max.Y),
		},
	}
}

// ring manages 2 or 3 command arena slots.
type ring struct {
	slots   [3]slot
	n       int
	k       int
	nextSeq uint64
}

func (r *ring) init(n int) {
	if n != 3 {
		n = 2
	}
	r.n = n
	r.k = 0
	for i := range n {
		r.slots[i].init()
	}
}

func (r *ring) setShared(shared *sharedUploadArena) {
	for i := range r.n {
		r.slots[i].shared = shared
	}
}

func (r *ring) cur() *slot {
	return &r.slots[r.k]
}

func (r *ring) advance() {
	r.k = (r.k + 1) % r.n
}
