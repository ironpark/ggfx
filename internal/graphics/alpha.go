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

package graphics

import (
	"encoding/binary"
	"fmt"
)

// Conversions between 1-byte alpha pixels and 4-byte premultiplied RGBA pixels. An alpha pixel a is
// the RGBA pixel (a, a, a, a): premultiplied white of alpha a.

// ExpandAlpha writes the RGBA pixels of the alpha pixels src into dst, len(dst) = 4 * len(src).
func ExpandAlpha(dst, src []byte) {
	if len(dst) != 4*len(src) {
		panic(fmt.Sprintf("graphics: len(dst) must be %d but %d at ExpandAlpha", 4*len(src), len(dst)))
	}
	n := len(src)
	if n == 0 {
		return
	}
	_ = src[n-1]
	_ = dst[4*n-1]

	i := 0
	for ; i+3 < n; i += 4 {
		a0 := uint64(uint32(src[i]) * 0x01010101)
		a1 := uint64(uint32(src[i+1]) * 0x01010101)
		a2 := uint64(uint32(src[i+2]) * 0x01010101)
		a3 := uint64(uint32(src[i+3]) * 0x01010101)
		binary.LittleEndian.PutUint64(dst[4*i:], a0|(a1<<32))
		binary.LittleEndian.PutUint64(dst[4*i+8:], a2|(a3<<32))
	}
	for ; i < n; i++ {
		binary.LittleEndian.PutUint32(dst[4*i:], uint32(src[i])*0x01010101)
	}
}

// ExtractChannel writes channel c (0 for red, 3 for alpha) of the RGBA pixels src into dst,
// len(src) = 4 * len(dst).
//
// The value an alpha image keeps of an RGBA pixel depends on where it comes from: a draw into one
// keeps the red channel, which the GPU writes, and pixels a caller gives keep their alpha.
func ExtractChannel(dst, src []byte, c int) {
	if len(src) != 4*len(dst) {
		panic(fmt.Sprintf("graphics: len(src) must be %d but %d at ExtractChannel", 4*len(dst), len(src)))
	}
	if c < 0 || c >= 4 {
		panic(fmt.Sprintf("graphics: channel must be in [0, 4) but %d at ExtractChannel", c))
	}
	n := len(dst)
	if n == 0 {
		return
	}
	_ = dst[n-1]
	_ = src[4*n-1]

	i := 0
	for ; i+7 < n; i += 8 {
		s := src[4*i+c : 4*i+c+29]
		d := dst[i : i+8]
		d[0] = s[0]
		d[1] = s[4]
		d[2] = s[8]
		d[3] = s[12]
		d[4] = s[16]
		d[5] = s[20]
		d[6] = s[24]
		d[7] = s[28]
	}
	for ; i < n; i++ {
		dst[i] = src[4*i+c]
	}
}
