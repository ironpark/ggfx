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

package remote

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"unsafe"
)

// Version is the version of the wire format the package doc describes.
const Version = 3

// Uniform deduplication flags encoded in opDrawTriangles (wire Version 3+).
const (
	// drawUniformReuseInternal omits the internal uniform block from opDrawTriangles,
	// reusing the previous draw's raw (pre-retarget) internal block within the same batch.
	drawUniformReuseInternal uint8 = 1 << 0
	// drawUniformReuseUser omits the user uniform block from opDrawTriangles,
	// reusing the previous draw's user block within the same batch.
	drawUniformReuseUser  uint8 = 1 << 1
	drawUniformKnownFlags       = drawUniformReuseInternal | drawUniformReuseUser
)

// The operations of a batch.
const (
	opSetVertices = iota + 1
	opNewImage
	opNewScreenImage
	opDisposeImage
	opNewShader
	opDisposeShader
	opWritePixels
	opDrawTriangles
	opPresent
	opDisposeSurface
)

const (
	batchMagic   = "GGFX"
	infoMagic    = "GGFI"
	trailerMagic = "GGSC"

	// HeaderSize is the size of a batch's fixed header.
	HeaderSize = 20

	// InfoSize is the size of an encoded Info.
	InfoSize = 12

	screenHeaderSize  = 16
	trailerFooterSize = 8 // uint32 screenCount + 4-byte trailerMagic

	// allDamaged is the damage count of a present that changed all of the screen.
	allDamaged = math.MaxUint32
)

// ErrMultiSurface reports that a single-surface helper was given a batch referencing more than
// one surface.
var ErrMultiSurface = errors.New("remote: batch references multiple surfaces")

// ScreenDesc describes one surface's active screen image referenced by a batch.
type ScreenDesc struct {
	SurfaceID     uint32
	ScreenID      uint32
	Width, Height int
}

// Info is what the viewer's driver answers to the queries an app's driver is asked, so that the
// app draws as it would on that driver: which way a projection goes, how large an image can be,
// which pixel formats there are, and the color space the screen is in.
type Info struct {
	ColorSpace   uint8
	FlipsY       bool
	A8           bool
	MaxImageSize int
}

// MarshalBinary encodes info with the version of this package.
func (info Info) MarshalBinary() ([]byte, error) {
	if info.ColorSpace > 2 {
		return nil, fmt.Errorf("remote: invalid color space %d", info.ColorSpace)
	}
	if info.MaxImageSize <= 0 || info.MaxImageSize > math.MaxInt32 {
		return nil, fmt.Errorf("remote: invalid max image size %d", info.MaxImageSize)
	}
	b := make([]byte, 0, InfoSize)
	b = append(b, infoMagic...)
	b = binary.LittleEndian.AppendUint16(b, Version)
	var flags uint8
	if info.FlipsY {
		flags |= 1
	}
	if info.A8 {
		flags |= 2
	}
	b = append(b, info.ColorSpace, flags)
	b = binary.LittleEndian.AppendUint32(b, uint32(info.MaxImageSize))
	return b, nil
}

// VersionError reports that the two sides speak different versions of the wire format.
type VersionError struct {
	Got, Want int
}

func (e *VersionError) Error() string {
	return fmt.Sprintf("remote: the other side speaks wire format version %d; this one speaks %d", e.Got, e.Want)
}

// UnmarshalBinary decodes an Info. It returns a *VersionError for another version of the format.
func (info *Info) UnmarshalBinary(b []byte) error {
	if len(b) < 6 || string(b[:4]) != infoMagic {
		return errors.New("remote: not a driver info")
	}
	if v := int(binary.LittleEndian.Uint16(b[4:])); v != Version {
		return &VersionError{Got: v, Want: Version}
	}
	if len(b) != InfoSize {
		return fmt.Errorf("remote: a driver info is %d bytes, not %d", InfoSize, len(b))
	}
	flags := b[7]
	if flags&^3 != 0 {
		return fmt.Errorf("remote: unknown driver info flags %#x", flags)
	}
	*info = Info{
		ColorSpace:   b[6],
		FlipsY:       flags&1 != 0,
		A8:           flags&2 != 0,
		MaxImageSize: int(binary.LittleEndian.Uint32(b[8:])),
	}
	if info.ColorSpace > 2 {
		return fmt.Errorf("remote: invalid color space %d", info.ColorSpace)
	}
	if info.MaxImageSize <= 0 || info.MaxImageSize > math.MaxInt32 {
		return fmt.Errorf("remote: invalid max image size %d", info.MaxImageSize)
	}
	return nil
}

// Header is the header of a batch.
type Header struct {
	// Screen is the app's screen image as of the end of the batch, and its size; 0 when the app
	// has none.
	Screen        uint32
	Width, Height int
}

// MaxSurfaces is the most surfaces one batch's screen trailer may list, and so the most surfaces
// an app's driver keeps at once. It bounds what a viewer allocates to parse a trailer before any
// Replayer limit applies.
const MaxSurfaces = 1024

// Batch is a batch whose fixed header and screen trailer ParseBatch validated: what a viewer
// parses once and then hands to (*Replayer).CheckScreens and (*Replayer).ReplayBatch, so that the
// trailer is neither read again nor read differently between the checks and the replay. A Batch
// refers to the bytes it was parsed from, which must not change until it is replayed.
type Batch struct {
	single    [1]ScreenDesc // inline storage when the trailer lists exactly 1 surface
	hasSingle bool
	screens   []ScreenDesc
	// ops is the batch up to the end of its operations, header included; nil for a zero Batch.
	ops []byte
}

// Screens returns the surfaces the batch references, sorted strictly ascending by SurfaceID,
// with their active screen as of the end of the batch. The slice is the Batch's own: callers must
// not modify it.
func (b *Batch) Screens() []ScreenDesc {
	if b.hasSingle {
		return b.single[:]
	}
	return b.screens
}

// ParseBatch validates batch's fixed header and end-of-batch screen trailer, returning the parsed
// batch, whose screens are sorted strictly ascending by SurfaceID. It returns a *VersionError for
// a batch of another wire version. It runs in time linear in the trailer's length, which is at
// most MaxSurfaces entries.
// ParseBatch performs wire-format validation only and does not check device MaxImageSize or
// Replayer resource limits; viewers should call (*Replayer).CheckScreens or
// (*Replayer).ScreenSizes before allocating targets.
func ParseBatch(batch []byte) (Batch, error) {
	if len(batch) < 6 || string(batch[:4]) != batchMagic {
		return Batch{}, errors.New("remote: not a batch")
	}
	if v := int(binary.LittleEndian.Uint16(batch[4:])); v != Version {
		return Batch{}, &VersionError{Got: v, Want: Version}
	}
	if len(batch) < HeaderSize+trailerFooterSize {
		return Batch{}, errors.New("remote: the batch's header is cut short")
	}
	if binary.LittleEndian.Uint16(batch[6:]) != 0 ||
		binary.LittleEndian.Uint32(batch[8:]) != 0 ||
		binary.LittleEndian.Uint32(batch[12:]) != 0 ||
		binary.LittleEndian.Uint32(batch[16:]) != 0 {
		return Batch{}, errors.New("remote: the batch's reserved header field is not 0")
	}
	n := len(batch)
	if string(batch[n-4:]) != trailerMagic {
		return Batch{}, errors.New("remote: the batch's screen trailer is missing")
	}
	count := binary.LittleEndian.Uint32(batch[n-8 : n-4])
	if count > MaxSurfaces {
		return Batch{}, fmt.Errorf("remote: the batch's screen trailer lists %d surfaces, more than %d", count, MaxSurfaces)
	}
	avail := uint64(n - HeaderSize - trailerFooterSize)
	if uint64(count)*screenHeaderSize > avail {
		return Batch{}, errors.New("remote: the batch's screen trailer is cut short")
	}
	opsEnd := n - trailerFooterSize - int(count)*screenHeaderSize
	if count == 0 {
		return Batch{ops: batch[:opsEnd:opsEnd]}, nil
	}
	if count == 1 {
		off := opsEnd
		surfaceID := binary.LittleEndian.Uint32(batch[off:])
		screenID := binary.LittleEndian.Uint32(batch[off+4:])
		w := int(binary.LittleEndian.Uint32(batch[off+8:]))
		h := int(binary.LittleEndian.Uint32(batch[off+12:]))
		if surfaceID == 0 {
			return Batch{}, fmt.Errorf("remote: invalid or unsorted surface id %d in screen trailer", surfaceID)
		}
		if screenID == 0 || w <= 0 || h <= 0 || w > math.MaxInt32 || h > math.MaxInt32 {
			return Batch{}, fmt.Errorf("remote: invalid screen in the batch's trailer: surface %d, screen %d, %dx%d", surfaceID, screenID, w, h)
		}
		return Batch{
			single: [1]ScreenDesc{{
				SurfaceID: surfaceID,
				ScreenID:  screenID,
				Width:     w,
				Height:    h,
			}},
			hasSingle: true,
			ops:       batch[:opsEnd:opsEnd],
		}, nil
	}
	screens := make([]ScreenDesc, count)
	// Surface ids are sorted, which makes them unique; screen ids are not, so catch duplicates
	// with a linear scan for small trailers and a map for larger ones.
	var screenIDs map[uint32]struct{}
	if count > 8 {
		screenIDs = make(map[uint32]struct{}, count)
	}
	var prevSurface uint32
	for i := range screens {
		off := opsEnd + i*screenHeaderSize
		surfaceID := binary.LittleEndian.Uint32(batch[off:])
		screenID := binary.LittleEndian.Uint32(batch[off+4:])
		w := int(binary.LittleEndian.Uint32(batch[off+8:]))
		h := int(binary.LittleEndian.Uint32(batch[off+12:]))
		if surfaceID == 0 || surfaceID <= prevSurface {
			return Batch{}, fmt.Errorf("remote: invalid or unsorted surface id %d in screen trailer", surfaceID)
		}
		if screenID == 0 || w <= 0 || h <= 0 || w > math.MaxInt32 || h > math.MaxInt32 {
			return Batch{}, fmt.Errorf("remote: invalid screen in the batch's trailer: surface %d, screen %d, %dx%d", surfaceID, screenID, w, h)
		}
		if screenIDs != nil {
			if _, dup := screenIDs[screenID]; dup {
				return Batch{}, fmt.Errorf("remote: duplicate screen id %d in screen trailer", screenID)
			}
			screenIDs[screenID] = struct{}{}
		} else {
			for j := range i {
				if screens[j].ScreenID == screenID {
					return Batch{}, fmt.Errorf("remote: duplicate screen id %d in screen trailer", screenID)
				}
			}
		}
		prevSurface = surfaceID
		screens[i] = ScreenDesc{
			SurfaceID: surfaceID,
			ScreenID:  screenID,
			Width:     w,
			Height:    h,
		}
	}
	return Batch{screens: screens, ops: batch[:opsEnd:opsEnd]}, nil
}

// ParseHeader returns the single-surface header of batch. It returns ErrMultiSurface if the batch
// references more than one surface, and a *VersionError for another wire version.
func ParseHeader(batch []byte) (Header, error) {
	b, err := ParseBatch(batch)
	if err != nil {
		return Header{}, err
	}
	screens := b.Screens()
	if len(screens) == 0 {
		return Header{}, nil
	}
	if len(screens) > 1 {
		return Header{}, ErrMultiSurface
	}
	return Header{
		Screen: screens[0].ScreenID,
		Width:  screens[0].Width,
		Height: screens[0].Height,
	}, nil
}

// enc appends to a batch.
type enc struct{ b []byte }

func (e *enc) u8(v uint8)   { e.b = append(e.b, v) }
func (e *enc) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) i32(v int)    { e.u32(uint32(int32(v))) }
func (e *enc) u64(v uint64) { e.b = binary.LittleEndian.AppendUint64(e.b, v) }

func (e *enc) rect(r image.Rectangle) {
	e.i32(r.Min.X)
	e.i32(r.Min.Y)
	e.i32(r.Max.X)
	e.i32(r.Max.Y)
}

// bytes appends an array.
func (e *enc) bytes(p []byte) {
	n := len(e.b)
	pad := (-n) & 3
	total := 4 + pad + len(p)
	e.b = slices.Grow(e.b, total)
	dst := e.b[n : n+total]
	binary.LittleEndian.PutUint32(dst, uint32(len(p)))
	clear(dst[4 : 4+pad])
	copy(dst[4+pad:], p)
	e.b = e.b[:n+total]
}

func (e *enc) f32s(v []float32) {
	if len(v) == 0 {
		e.bytes(nil)
		return
	}
	e.bytes(unsafe.Slice((*byte)(unsafe.Pointer(&v[0])), 4*len(v)))
}

func (e *enc) u32s(v []uint32) {
	if len(v) == 0 {
		e.bytes(nil)
		return
	}
	e.bytes(unsafe.Slice((*byte)(unsafe.Pointer(&v[0])), 4*len(v)))
}

// writeHeader writes the fixed batch header into dst[:HeaderSize] without allocating.
func writeHeader(dst []byte) {
	_ = dst[HeaderSize-1]
	copy(dst[:4], batchMagic)
	binary.LittleEndian.PutUint16(dst[4:6], Version)
	clear(dst[6:HeaderSize])
}

// appendTrailer appends the screen trailer to dst and returns the extended slice.
func appendTrailer(dst []byte, screens []ScreenDesc) []byte {
	dst = slices.Grow(dst, len(screens)*screenHeaderSize+trailerFooterSize)
	for _, s := range screens {
		dst = binary.LittleEndian.AppendUint32(dst, s.SurfaceID)
		dst = binary.LittleEndian.AppendUint32(dst, s.ScreenID)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(s.Width))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(s.Height))
	}
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(screens)))
	dst = append(dst, trailerMagic...)
	return dst
}

// startBatch writes the fixed batch header into e.b.
func (e *enc) startBatch() {
	e.b = slices.Grow(e.b[:0], HeaderSize)[:HeaderSize]
	writeHeader(e.b)
}

// finishBatch appends the screen trailer for screens to e.b.
func (e *enc) finishBatch(screens ...ScreenDesc) {
	e.b = appendTrailer(e.b, screens)
}

// errShort is the error of a batch that ends in the middle of an operation.
var errShort = errors.New("remote: the batch ends in the middle of an operation")

// dec reads a batch. A read past the end sets err and returns zeros, so that a sequence of reads
// can be checked once.
type dec struct {
	b   []byte
	p   int
	err error
}

func (d *dec) more() bool { return d.err == nil && d.p < len(d.b) }

func (d *dec) need(n int) bool {
	if d.err != nil {
		return false
	}
	if n < 0 || n > len(d.b)-d.p {
		d.err = errShort
		return false
	}
	return true
}

func (d *dec) u8() uint8 {
	if !d.need(1) {
		return 0
	}
	v := d.b[d.p]
	d.p++
	return v
}

func (d *dec) u32() uint32 {
	if !d.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(d.b[d.p:])
	d.p += 4
	return v
}

func (d *dec) u64() uint64 {
	if !d.need(8) {
		return 0
	}
	v := binary.LittleEndian.Uint64(d.b[d.p:])
	d.p += 8
	return v
}

func (d *dec) rect() image.Rectangle {
	x0, y0 := int32(d.u32()), int32(d.u32())
	x1, y1 := int32(d.u32()), int32(d.u32())
	return image.Rectangle{Min: image.Pt(int(x0), int(y0)), Max: image.Pt(int(x1), int(y1))}
}

// count reads a count of items each at least size bytes long, and checks that they can fit in
// what is left, so that a corrupt count cannot make the reader allocate much.
func (d *dec) count(size int) int {
	n := d.u32()
	if d.err != nil {
		return 0
	}
	if uint64(n)*uint64(size) > uint64(len(d.b)-d.p) {
		d.err = errShort
		return 0
	}
	return int(n)
}

// bytes returns the next array, in place.
func (d *dec) bytes() []byte {
	n := d.u32()
	if d.err != nil {
		return nil
	}
	for d.p%4 != 0 {
		if !d.need(1) {
			return nil
		}
		d.p++
	}
	if uint64(n) > uint64(len(d.b)-d.p) {
		d.err = errShort
		return nil
	}
	v := d.b[d.p : d.p+int(n) : d.p+int(n)]
	d.p += int(n)
	return v
}

// f32s returns the next array as float32s: in place when the batch is 4-byte aligned in memory, as
// a Go allocation or a mapped page is, and copied otherwise. Every platform ggfx runs on is
// little-endian, the format's own order, which in place relies on.
func (d *dec) f32s() []float32 {
	b := d.bytes()
	if d.err != nil || len(b) == 0 {
		return nil
	}
	if len(b)%4 != 0 {
		d.err = errors.New("remote: a float32 array's length is not a multiple of 4")
		return nil
	}
	if uintptr(unsafe.Pointer(&b[0]))%4 != 0 {
		v := make([]float32, len(b)/4)
		for i := range v {
			v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
		}
		return v
	}
	return unsafe.Slice((*float32)(unsafe.Pointer(&b[0])), len(b)/4)
}

// u32s is f32s for uint32s.
func (d *dec) u32s() []uint32 {
	b := d.bytes()
	if d.err != nil || len(b) == 0 {
		return nil
	}
	if len(b)%4 != 0 {
		d.err = errors.New("remote: a uint32 array's length is not a multiple of 4")
		return nil
	}
	if uintptr(unsafe.Pointer(&b[0]))%4 != 0 {
		v := make([]uint32, len(b)/4)
		for i := range v {
			v[i] = binary.LittleEndian.Uint32(b[4*i:])
		}
		return v
	}
	return unsafe.Slice((*uint32)(unsafe.Pointer(&b[0])), len(b)/4)
}
