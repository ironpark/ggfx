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

package vtest

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
)

const (
	fuzzMaxInput = 256 << 10 // longest input that one run tests
	fuzzMaxBytes = 256 << 20 // largest total of resource bytes
	fuzzMaxGet   = 64 << 20  // largest total of Get bytes, which keeps a run fast
	fuzzCaps1    = 8 + 308   // length of a GET_CAPS reply
	fuzzCaps2    = 8 + 1384  // length of a GET_CAPS2 reply
	fuzzBusy     = 12        // length of a RESOURCE_BUSY_WAIT reply
)

// fuzzBackend keeps the sizes that one connection holds, and it verifies
// the sizes of each request.
type fuzzBackend struct {
	t         *testing.T
	resources map[uint32]uint64
	resBytes  uint64
	getBytes  uint64
	getSizes  map[int]bool
	closes    int
}

func newFuzzBackend(t *testing.T) *fuzzBackend {
	return &fuzzBackend{t: t, resources: map[uint32]uint64{}, getSizes: map[int]bool{}}
}

func (b *fuzzBackend) Caps() (v1, v2 []byte) {
	return make([]byte, 308), make([]byte, 1384)
}

func (b *fuzzBackend) CreateResource(r ResourceArgs) error {
	if _, ok := b.resources[r.Handle]; ok {
		return fmt.Errorf("fuzz: handle %d exists", r.Handle)
	}
	pixels := uint64(r.Width) * uint64(r.Height)
	if pixels > fuzzMaxBytes/4 || b.resBytes+4*pixels > fuzzMaxBytes {
		return errors.New("fuzz: resources above 256 MiB")
	}
	size := 4 * pixels
	b.resources[r.Handle] = size
	b.resBytes += size
	return nil
}

func (b *fuzzBackend) UnrefResource(handle uint32) error {
	b.resBytes -= b.resources[handle]
	delete(b.resources, handle)
	return nil
}

func (b *fuzzBackend) Put(t Transfer, data []byte) error {
	if uint64(len(data)) != uint64(t.Size) {
		b.t.Errorf("Put got %d bytes, announced %d", len(data), t.Size)
	}
	return nil
}

func (b *fuzzBackend) Get(t Transfer) ([]byte, error) {
	if b.getBytes+uint64(t.Size) > fuzzMaxGet {
		return nil, errors.New("fuzz: transfers above 64 MiB")
	}
	b.getBytes += uint64(t.Size)
	b.getSizes[int(t.Size)] = true
	return make([]byte, t.Size), nil
}

func (b *fuzzBackend) Submit(words []uint32) error {
	if len(words) > maxSubmitWords {
		b.t.Errorf("Submit got %d words, above the limit of %d", len(words), maxSubmitWords)
	}
	return nil
}

func (b *fuzzBackend) Close() {
	b.closes++
}

// fuzzWriter verifies that each reply has a length that fits a request.
type fuzzWriter struct {
	t *testing.T
	b *fuzzBackend
}

func (w fuzzWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n != fuzzBusy && n != fuzzCaps1 && n != fuzzCaps2 && !w.b.getSizes[n] {
		w.t.Errorf("reply of %d bytes fits no request", n)
	}
	return n, nil
}

// fuzzSeeds returns one message of each kind, both recordings, and truncated
// forms of them.
func fuzzSeeds(f *testing.F) [][]byte {
	seeds := [][]byte{
		frame(0, proto.MsgGetCaps, nil),
		frame(10, proto.MsgResourceCreate, wordBytes(1, 2, 67, 10, 64, 64, 1, 1, 0, 0)),
		frame(1, proto.MsgResourceUnref, wordBytes(1)),
		frame(11, proto.MsgTransferGet, transferBody(Transfer{Handle: 1, Stride: 256, W: 1, H: 1, D: 1, Size: 4})),
		append(frame(12, proto.MsgTransferPut, transferBody(Transfer{Handle: 2, Stride: 60, W: 60, H: 1, D: 1, Size: 1})), 0x01),
		frame(2, proto.MsgSubmitCmd, wordBytes(0x00020001, 0)),
		frame(2, proto.MsgResourceBusyWait, wordBytes(1, 0)),
		frame(5, proto.MsgCreateRenderer, []byte("mesa\x00")),
		frame(0, proto.MsgGetCaps2, nil),
		frame(0, proto.MsgPingProtocolVersion, nil),
	}
	clearStream, _ := clientBytes(loadRecording(f, "clear.stream"))
	triangle, _ := clientBytes(loadRecording(f, "triangle.stream"))
	seeds = append(seeds,
		clearStream,
		triangle,
		clearStream[:len(clearStream)-1],
		triangle[:len(triangle)/2],
		triangle[:len(triangle)-1],
		triangle[:3],
	)
	return seeds
}

// FuzzServe runs Serve on arbitrary client streams.
func FuzzServe(f *testing.F) {
	for _, seed := range fuzzSeeds(f) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		if len(input) > fuzzMaxInput {
			return
		}
		b := newFuzzBackend(t)
		err := Serve(duplex{bytes.NewReader(input), fuzzWriter{t: t, b: b}}, b)
		if b.closes != 1 {
			t.Errorf("Close called %d times, want 1", b.closes)
		}
		if err != nil && !strings.HasPrefix(err.Error(), "vtest: ") {
			t.Errorf("error %q does not start with vtest: ", err.Error())
		}
	})
}
