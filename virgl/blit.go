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

package virgl

import (
	"errors"
	"fmt"
	"image"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// The words of BLIT. Word 0 holds the color mask in bits 0 to 3 and the linear filter in bit 8. Words 1
// and 2 are 0 in each recording. Words 3 to 11 are the destination box, and words 12 to 20 are the source
// box. A box is the handle, level, format, x, y, z, width, height, and depth of a resource.
const (
	blitWords     = 21
	blitMaskAll   = 0xf    // the four color channels
	blitFilterBit = 1 << 8 // the linear filter
	blitKnownBits = blitMaskAll | blitFilterBit
	blitDstWord   = 3  // first word of the destination box, after words 0 to 2
	blitSrcWord   = 12 // first word of the source box
	blitBoxWords  = 9
)

// blitBox is one box of BLIT. The coordinates and the sizes are signed. A negative source height reads
// the rows from y-1 down to y+h, which flips the rows.
type blitBox struct {
	side    string // "destination" or "source", for the errors
	handle  uint32
	level   uint32
	format  uint32
	x, y, z int64
	w, h, d int64
}

// decodeBlitBox returns the box of BLIT at words[0:9].
func decodeBlitBox(side string, words []uint32) blitBox {
	signed := func(i int) int64 { return int64(int32(words[i])) }
	return blitBox{
		side: side, handle: words[0], level: words[1], format: words[2],
		x: signed(3), y: signed(4), z: signed(5), w: signed(6), h: signed(7), d: signed(8),
	}
}

// verifyLayer fails unless the box names level 0, a color format, z 0, and depth 1.
func (b blitBox) verifyLayer() error {
	if b.level != 0 {
		return fmt.Errorf("virgl: %s level %d, want 0", b.side, b.level)
	}
	if isDepthFormat(b.format) {
		return fmt.Errorf("virgl: %s format %d is a depth format", b.side, b.format)
	}
	if b.z != 0 {
		return fmt.Errorf("virgl: %s z %d, want 0", b.side, b.z)
	}
	if b.d != 1 {
		return fmt.Errorf("virgl: %s depth %d, want 1", b.side, b.d)
	}
	return nil
}

// rows returns the first row and the end row of the box. A negative height counts down from y.
func (b blitBox) rows() (int64, int64) {
	if b.h < 0 {
		return b.y + b.h, b.y
	}
	return b.y, b.y + b.h
}

// verifyInside fails unless the box is inside the resource r.
func (b blitBox) verifyInside(r *resource) error {
	if b.x < 0 || b.x+b.w > int64(r.args.Width) {
		return fmt.Errorf("virgl: %s columns %d to %d are outside the width %d of resource %d",
			b.side, b.x, b.x+b.w, r.args.Width, b.handle)
	}
	first, end := b.rows()
	if first < 0 || end > int64(r.args.Height) {
		return fmt.Errorf("virgl: %s rows %d to %d are outside the height %d of resource %d",
			b.side, first, end, r.args.Height, b.handle)
	}
	return nil
}

// blitCommand copies a box of one color texture to another. The two boxes have one size, and the copy
// has no filter. A negative source height flips the rows, and a pair of formats with the B and R bytes
// in two orders swaps them. Every word and each resource is verified before the copy, so a refused BLIT
// copies nothing. A BLIT counts toward the draw limit of its submit, as a draw of zero vertices.
func (d *Decoder) blitCommand(args []uint32) error {
	if len(args) != blitWords {
		return fmt.Errorf("virgl: got %d words, want %d", len(args), blitWords)
	}
	if err := d.countDraw(0); err != nil {
		return err
	}
	if err := verifyBlitWords(args[:blitDstWord]); err != nil {
		return err
	}
	dst := decodeBlitBox("destination", args[blitDstWord:blitDstWord+blitBoxWords])
	src := decodeBlitBox("source", args[blitSrcWord:blitSrcWord+blitBoxWords])
	if err := verifyBlitBoxes(dst, src); err != nil {
		return err
	}
	dstTex, dstRes, err := d.blitResource(dst)
	if err != nil {
		return err
	}
	srcTex, srcRes, err := d.blitResource(src)
	if err != nil {
		return err
	}
	if src.handle == dst.handle {
		return fmt.Errorf("virgl: the source and the destination are resource %d", src.handle)
	}
	// textureFormat accepted both formats when the resources were created.
	srcFormat, _ := textureFormat(srcRes.args.Format)
	dstFormat, _ := textureFormat(dstRes.args.Format)
	if err := gpu3d.ValidateCopyFormats(srcFormat, dstFormat); err != nil {
		return fmt.Errorf("virgl: copy from resource %d (virgl format %d) to resource %d (virgl format %d): %w",
			src.handle, src.format, dst.handle, dst.format, err)
	}
	if dst.w == 0 || dst.h == 0 {
		return nil
	}
	first, end := src.rows()
	c := gpu3d.TextureCopy{
		Src:       srcTex,
		Dst:       dstTex,
		SrcRect:   image.Rect(int(src.x), int(first), int(src.x+src.w), int(end)),
		DstOrigin: image.Pt(int(dst.x), int(dst.y)),
		FlipY:     src.h < 0,
	}
	if err := d.dev.CopyTexture(c); err != nil {
		return fmt.Errorf("virgl: copy from resource %d to resource %d: %w", src.handle, dst.handle, err)
	}
	return nil
}

// errLinearBlit is the error for the filter bit of BLIT. A copy without a scale needs no filter.
var errLinearBlit = errors.New("virgl: the linear filter is not supported")

// verifyBlitWords verifies word 0 and the two zero words of BLIT.
func verifyBlitWords(words []uint32) error {
	mask := words[0]
	if mask&^blitKnownBits != 0 {
		return fmt.Errorf("virgl: word 0 %#x has a bit other than the mask and the filter", mask)
	}
	if mask&blitFilterBit != 0 {
		return errLinearBlit
	}
	if mask != blitMaskAll {
		return fmt.Errorf("virgl: mask %#x, want %#x", mask, blitMaskAll)
	}
	for i := 1; i < len(words); i++ {
		if words[i] != 0 {
			return fmt.Errorf("virgl: word %d is %#x, want 0", i, words[i])
		}
	}
	return nil
}

// verifyBlitBoxes verifies the layers and the sizes of the two boxes. Only the source height can be
// negative, and the two boxes must have one size.
func verifyBlitBoxes(dst, src blitBox) error {
	for _, b := range []blitBox{dst, src} {
		if err := b.verifyLayer(); err != nil {
			return err
		}
	}
	switch {
	case dst.w < 0:
		return fmt.Errorf("virgl: destination width %d, want at least 0", dst.w)
	case dst.h < 0:
		return fmt.Errorf("virgl: destination height %d, want at least 0", dst.h)
	case src.w < 0:
		return fmt.Errorf("virgl: source width %d, want at least 0", src.w)
	}
	srcH := src.h
	if srcH < 0 {
		srcH = -srcH
	}
	if dst.w != src.w || dst.h != srcH {
		return fmt.Errorf("virgl: the destination box is %d x %d and the source box is %d x %d, a scale is not supported",
			dst.w, dst.h, src.w, srcH)
	}
	return nil
}

// blitResource returns the texture and the record of the color texture of the box b. The format of the
// box must equal the format of the resource, and the box must be inside the resource.
func (d *Decoder) blitResource(b blitBox) (gpu3d.Texture, *resource, error) {
	tex, res, err := d.res.colorTexture(b.handle)
	if err != nil {
		return nil, nil, err
	}
	if b.format != res.args.Format {
		return nil, nil, fmt.Errorf("virgl: %s format %d, resource %d has format %d", b.side, b.format, b.handle, res.args.Format)
	}
	if err := b.verifyInside(res); err != nil {
		return nil, nil, err
	}
	return tex, res, nil
}
