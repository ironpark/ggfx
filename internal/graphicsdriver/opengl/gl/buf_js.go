// Copyright 2019 The Ebiten Authors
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

package gl

import (
	"syscall/js"
	"unsafe"

	"github.com/ironpark/ggfx/internal/recent"
)

var (
	arrayBuffer = js.Global().Get("ArrayBuffer")
	uint8Array  = js.Global().Get("Uint8Array")
)

const (
	minTmpArrayBufferBytes         = 16
	maxRetainedTmpArrayBufferBytes = 4 << 20 // 4 MiB
)

// tmpArrayBufferState owns the reusable JS ArrayBuffer/Uint8Array scratch for a WebGL context,
// used at gl.readPixels, gl.bufferSubData, and gl.texSubImage2D.
type tmpArrayBufferState struct {
	byteLength int
	buf        js.Value
	uint8Arr   js.Value
	use        recent.Peak
}

func (b *tmpArrayBufferState) ensureSize(byteLength int) {
	c := min(b.use.Capacity(b.byteLength, byteLength, minTmpArrayBufferBytes), maxRetainedTmpArrayBufferBytes)
	if b.byteLength == 0 || c != b.byteLength {
		b.byteLength = c
		b.buf = arrayBuffer.New(c)
		b.uint8Arr = uint8Array.New(b.buf)
	}
}

// trim shrinks the scratch ArrayBuffer to at most min(recent.Peak, maxRetainedTmpArrayBufferBytes),
// or releases it completely once its recent peak has aged out to zero.
func (b *tmpArrayBufferState) trim() {
	b.use.AdvanceTo(recent.Now())
	peak := b.use.Max()
	if peak == 0 {
		b.release()
		return
	}
	target := min(recent.NextPowerOf2(max(peak, minTmpArrayBufferBytes)), maxRetainedTmpArrayBufferBytes)
	if b.byteLength > target {
		b.byteLength = target
		b.buf = arrayBuffer.New(target)
		b.uint8Arr = uint8Array.New(b.buf)
	}
}

func (b *tmpArrayBufferState) release() {
	b.byteLength = 0
	b.buf = js.Value{}
	b.uint8Arr = js.Value{}
	b.use = recent.Peak{}
}

// tmpUint8ArrayFromSlice returns a Uint8Array whose byte length is at least minLength elements of T.
// Be careful that the length can exceed the given byte length.
// data is copied to the head of the array for initialization, or nil if you don't need initialization.
// Pass T explicitly for nil, e.g. tmpUint8ArrayFromSlice[uint8](b, n, nil).
func tmpUint8ArrayFromSlice[T numeric](b *tmpArrayBufferState, minLength int, data []T) js.Value {
	byteLength := minLength * int(unsafe.Sizeof(T(0)))
	if byteLength > maxRetainedTmpArrayBufferBytes {
		arr := uint8Array.New(arrayBuffer.New(byteLength))
		copySliceToTemporaryArrayBuffer(arr, data)
		return arr
	}
	b.ensureSize(byteLength)
	copySliceToTemporaryArrayBuffer(b.uint8Arr, data)
	return b.uint8Arr
}
