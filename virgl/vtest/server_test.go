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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx/virgl/proto"
)

// maxRefusedAlloc is the most that one refused message may allocate.
const maxRefusedAlloc = 2 << 20

// transferBytes is the size of the fixed part of a transfer.
const transferBytes = 4 * transferWords

// pattern returns n bytes that depend on seed.
func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7) + seed
	}
	return b
}

// frame returns one client message: the length word, the ID word, and the body.
func frame(length, id uint32, body []byte) []byte {
	return append(wordBytes(length, id), body...)
}

// transferBody returns the eleven words of a transfer.
func transferBody(t Transfer) []byte {
	return wordBytes(t.Handle, t.Level, t.Stride, t.LayerStride, t.X, t.Y, t.Z, t.W, t.H, t.D, t.Size)
}

// putLength returns the header length of TRANSFER_PUT for size bytes.
func putLength(size uint32) uint32 {
	return uint32(11 + (uint64(size)+3)/4)
}

// preview returns the bytes in hex, or the count when the slice is long.
func preview(p []byte) string {
	if len(p) > 64 {
		return fmt.Sprintf("%d bytes", len(p))
	}
	return fmt.Sprintf("%x", p)
}

// wordsPreview returns the words, or the count when the slice is long.
func wordsPreview(w []uint32) string {
	if len(w) > 16 {
		return fmt.Sprintf("%d words", len(w))
	}
	return fmt.Sprintf("%v", w)
}

// fakeBackend records each call as one string and returns prepared results.
type fakeBackend struct {
	calls     []string
	closes    int
	v1, v2    []byte
	get       func(Transfer) ([]byte, error) // nil returns Size zero bytes
	errCreate error
	errUnref  error
	errPut    error
	errGet    error
	errSubmit error
	submitted [][]uint32
	puts      [][]byte
}

func (f *fakeBackend) Caps() (v1, v2 []byte) {
	f.calls = append(f.calls, "caps")
	return f.v1, f.v2
}

func (f *fakeBackend) CreateResource(r ResourceArgs) error {
	f.calls = append(f.calls, fmt.Sprintf("create %v", r))
	return f.errCreate
}

func (f *fakeBackend) UnrefResource(handle uint32) error {
	f.calls = append(f.calls, fmt.Sprintf("unref %d", handle))
	return f.errUnref
}

func (f *fakeBackend) Put(t Transfer, data []byte) error {
	f.calls = append(f.calls, fmt.Sprintf("put %v data=%s", t, preview(data)))
	f.puts = append(f.puts, data)
	return f.errPut
}

func (f *fakeBackend) Get(t Transfer) ([]byte, error) {
	f.calls = append(f.calls, fmt.Sprintf("get %v", t))
	if f.errGet != nil {
		return nil, f.errGet
	}
	if f.get != nil {
		return f.get(t)
	}
	return make([]byte, t.Size), nil
}

func (f *fakeBackend) Submit(words []uint32) error {
	f.calls = append(f.calls, "submit "+wordsPreview(words))
	f.submitted = append(f.submitted, words)
	return f.errSubmit
}

func (f *fakeBackend) Close() {
	f.closes++
}

// newFake returns a backend with the capability bytes of a test.
func newFake() *fakeBackend {
	return &fakeBackend{v1: pattern(308, 1), v2: pattern(1384, 2)}
}

// duplex joins a reader and a writer into one io.ReadWriter.
type duplex struct {
	io.Reader
	io.Writer
}

// recordWriter keeps each Write call as one entry.
type recordWriter struct {
	writes [][]byte
}

func (w *recordWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, append([]byte(nil), p...))
	return len(p), nil
}

// serveBytes runs Serve on input and returns the reply writes and the error.
func serveBytes(input []byte, b Backend) ([][]byte, error) {
	var w recordWriter
	err := Serve(duplex{bytes.NewReader(input), &w}, b)
	return w.writes, err
}

// sameWrites reports whether two lists of writes hold the same bytes.
func sameWrites(got, want [][]byte) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !bytes.Equal(got[i], want[i]) {
			return false
		}
	}
	return true
}

// countPrefix counts the calls that start with prefix.
func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// putCase returns the requests of one TRANSFER_PUT of size bytes and one
// RESOURCE_UNREF, and the backend call of the transfer.
func putCase(size int) ([]byte, string) {
	tr := Transfer{Handle: 2, Stride: 60, X: 3, Y: 5, W: 60, H: 1, D: 1, Size: uint32(size)}
	data := pattern(size, 9)
	input := frame(putLength(uint32(size)), proto.MsgTransferPut, transferBody(tr))
	input = append(input, data...)
	input = append(input, frame(1, proto.MsgResourceUnref, wordBytes(7))...)
	return input, fmt.Sprintf("put %v data=%s", tr, preview(data))
}

// loadRecording reads a recording of testdata.
func loadRecording(tb testing.TB, name string) []proto.Message {
	tb.Helper()
	msgs, err := proto.ReadStream("../testdata/" + name)
	if err != nil {
		tb.Fatal(err)
	}
	return msgs
}

// clientBytes joins the client messages of a recording. It also returns the
// offset where each client message ends.
func clientBytes(msgs []proto.Message) (data []byte, ends []int) {
	for _, m := range msgs {
		if m.Server {
			continue
		}
		data = append(data, m.Data...)
		ends = append(ends, len(data))
	}
	return data, ends
}

// checkRefused verifies that Serve refused a message before it called the
// backend or wrote a reply.
func checkRefused(t *testing.T, err error, writes [][]byte, fb *fakeBackend, msg, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Serve returned nil, want an error with %q", want)
	}
	prefix := "vtest: " + msg + ": "
	if !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want prefix %q and text %q", err, prefix, want)
	}
	if len(writes) != 0 || len(fb.calls) != 0 {
		t.Errorf("writes = %d, calls = %q, want none", len(writes), fb.calls)
	}
	if fb.closes != 1 {
		t.Errorf("Close called %d times, want 1", fb.closes)
	}
}

// scriptedWriter fails each Write, or it writes one byte less without an error.
type scriptedWriter struct {
	err   error
	short bool
	calls int
}

func (w *scriptedWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) - 1, nil
	}
	return 0, w.err
}

// failReader returns its data, then the error.
type failReader struct {
	data []byte
	err  error
}

func (r *failReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestServeMessages(t *testing.T) {
	v1 := pattern(308, 1)
	v2 := pattern(1384, 2)
	getReply := []byte{0x11, 0x22, 0x33, 0x44}
	type testCase struct {
		name   string
		input  []byte
		get    func(Transfer) ([]byte, error)
		writes [][]byte
		calls  []string
	}
	cases := []testCase{
		{
			name:   "GET_CAPS",
			input:  frame(0, proto.MsgGetCaps, nil),
			writes: [][]byte{append(wordBytes(309, 1), v1...)},
			calls:  []string{"caps"},
		},
		{
			name:   "GET_CAPS2",
			input:  frame(0, proto.MsgGetCaps2, nil),
			writes: [][]byte{append(wordBytes(1385, 2), v2...)},
			calls:  []string{"caps"},
		},
		{
			name:  "RESOURCE_CREATE",
			input: frame(10, proto.MsgResourceCreate, wordBytes(1, 2, 67, 10, 64, 64, 1, 1, 0, 0)),
			calls: []string{"create {1 2 67 10 64 64 1 1 0 0}"},
		},
		{
			name:  "RESOURCE_UNREF",
			input: frame(1, proto.MsgResourceUnref, wordBytes(7)),
			calls: []string{"unref 7"},
		},
		{
			name: "TRANSFER_GET",
			input: frame(11, proto.MsgTransferGet, transferBody(Transfer{
				Handle: 2, Level: 1, Stride: 256, X: 5, Y: 7, W: 4, H: 1, D: 1, Size: 4,
			})),
			get:    func(Transfer) ([]byte, error) { return getReply, nil },
			writes: [][]byte{getReply},
			calls:  []string{"get {2 1 256 0 5 7 0 4 1 1 4}"},
		},
		{
			name:  "TRANSFER_GET size 0",
			input: frame(11, proto.MsgTransferGet, transferBody(Transfer{Handle: 2, Stride: 60, W: 60, H: 1, D: 1})),
			calls: []string{"get {2 0 60 0 0 0 0 60 1 1 0}"},
		},
		{
			name:  "SUBMIT_CMD",
			input: frame(3, proto.MsgSubmitCmd, wordBytes(0x00020001, 0xdeadbeef, 7)),
			calls: []string{"submit [131073 3735928559 7]"},
		},
		{
			name:  "SUBMIT_CMD length 0",
			input: frame(0, proto.MsgSubmitCmd, nil),
			calls: []string{"submit []"},
		},
		{
			name:   "RESOURCE_BUSY_WAIT",
			input:  frame(2, proto.MsgResourceBusyWait, wordBytes(9, 1)),
			writes: [][]byte{wordBytes(1, 7, 0)},
		},
		{
			name:  "CREATE_RENDERER",
			input: frame(5, proto.MsgCreateRenderer, []byte("mesa\x00")),
		},
		{
			name:   "CREATE_RENDERER then GET_CAPS",
			input:  append(frame(5, proto.MsgCreateRenderer, []byte("mesa\x00")), frame(0, proto.MsgGetCaps, nil)...),
			writes: [][]byte{append(wordBytes(309, 1), v1...)},
			calls:  []string{"caps"},
		},
		{
			name:  "PING_PROTOCOL_VERSION",
			input: frame(0, proto.MsgPingProtocolVersion, nil),
		},
	}
	for _, n := range []int{0, 1, 3, 4, 60} {
		input, call := putCase(n)
		cases = append(cases, testCase{
			name:  fmt.Sprintf("TRANSFER_PUT size %d", n),
			input: input,
			calls: []string{call, "unref 7"},
		})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb := &fakeBackend{v1: v1, v2: v2, get: c.get}
			writes, err := serveBytes(c.input, fb)
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
			if !sameWrites(writes, c.writes) {
				t.Errorf("writes = %x, want %x", writes, c.writes)
			}
			if !slices.Equal(fb.calls, c.calls) {
				t.Errorf("calls = %q, want %q", fb.calls, c.calls)
			}
			if fb.closes != 1 {
				t.Errorf("Close called %d times, want 1", fb.closes)
			}
		})
	}
}

func TestServeLengths(t *testing.T) {
	const big = 0xffffffff
	cases := []struct {
		msg   string // message name in the error text
		input []byte
		want  string // text that the error must contain
	}{
		{"GET_CAPS", frame(1, proto.MsgGetCaps, nil), "length 1, want 0"},
		{"RESOURCE_CREATE", frame(9, proto.MsgResourceCreate, nil), "length 9, want 10"},
		{"RESOURCE_CREATE", frame(11, proto.MsgResourceCreate, nil), "length 11, want 10"},
		{"RESOURCE_UNREF", frame(0, proto.MsgResourceUnref, nil), "length 0, want 1"},
		{"RESOURCE_UNREF", frame(2, proto.MsgResourceUnref, nil), "length 2, want 1"},
		{"TRANSFER_GET", frame(10, proto.MsgTransferGet, nil), "length 10, want 11"},
		{"TRANSFER_GET", frame(12, proto.MsgTransferGet, nil), "length 12, want 11"},
		{"TRANSFER_PUT", frame(10, proto.MsgTransferPut, nil), "length 10, want at least 11"},
		{"TRANSFER_PUT", frame(12, proto.MsgTransferPut, transferBody(Transfer{})), "length 12, want 11 for size 0"},
		{"SUBMIT_CMD", frame(16777217, proto.MsgSubmitCmd, nil), "length 16777217, want at most 16777216"},
		{"RESOURCE_BUSY_WAIT", frame(1, proto.MsgResourceBusyWait, nil), "length 1, want 2"},
		{"RESOURCE_BUSY_WAIT", frame(3, proto.MsgResourceBusyWait, nil), "length 3, want 2"},
		{"CREATE_RENDERER", frame(0, proto.MsgCreateRenderer, nil), "length 0, want 1 to 4096"},
		{"CREATE_RENDERER", frame(4097, proto.MsgCreateRenderer, nil), "length 4097, want 1 to 4096"},
		{"GET_CAPS2", frame(1, proto.MsgGetCaps2, nil), "length 1, want 0"},
		{"PING_PROTOCOL_VERSION", frame(1, proto.MsgPingProtocolVersion, nil), "length 1, want 0"},
		{"message 0", frame(0, 0, nil), "unknown ID"},
		{"message 11", frame(0, 11, nil), "unknown ID"},
		{"message 99", frame(0, 99, nil), "unknown ID"},
		{"message 4294967295", frame(0, big, nil), "unknown ID"},
		{"TRANSFER_GET", frame(11, proto.MsgTransferGet, transferBody(Transfer{Size: 1<<26 + 1})),
			"size 67108865 is above 64 MiB"},
		{"TRANSFER_PUT", frame(putLength(1<<26+1), proto.MsgTransferPut, transferBody(Transfer{Size: 1<<26 + 1})),
			"size 67108865 is above 64 MiB"},
		// The header length 11 equals the 32-bit sum of the size, so only the
		// 64-bit length of the data rejects it.
		{"TRANSFER_PUT", frame(11, proto.MsgTransferPut, transferBody(Transfer{Size: big})),
			"length 11, want 1073741835 for size 4294967295"},
		{"TRANSFER_PUT", frame(putLength(big), proto.MsgTransferPut, transferBody(Transfer{Size: big})),
			"size 4294967295 is above 64 MiB"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s %s", c.msg, c.want), func(t *testing.T) {
			fb := newFake()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			writes, err := serveBytes(c.input, fb)
			runtime.ReadMemStats(&after)
			checkRefused(t, err, writes, fb, c.msg, c.want)
			if d := after.TotalAlloc - before.TotalAlloc; d > maxRefusedAlloc {
				t.Errorf("refused message allocated %d bytes, want at most %d", d, maxRefusedAlloc)
			}
		})
	}
}

func TestServeGetLength(t *testing.T) {
	cases := []struct {
		name string
		size uint32
		got  int
	}{
		{"one byte too few", 4, 3},
		{"one byte too many", 4, 5},
		{"one byte for size 0", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb := newFake()
			fb.get = func(Transfer) ([]byte, error) { return make([]byte, c.got), nil }
			input := frame(11, proto.MsgTransferGet, transferBody(Transfer{Handle: 2, Size: c.size}))
			writes, err := serveBytes(input, fb)
			want := fmt.Sprintf("vtest: TRANSFER_GET: backend returned %d bytes, want %d", c.got, c.size)
			if err == nil || err.Error() != want {
				t.Errorf("error = %v, want %q", err, want)
			}
			if len(writes) != 0 {
				t.Errorf("wrote %d replies, want none", len(writes))
			}
			if fb.closes != 1 {
				t.Errorf("Close called %d times, want 1", fb.closes)
			}
		})
	}
}

func TestServeRecordings(t *testing.T) {
	type reply struct {
		id   uint32
		data []byte
	}
	var input []byte
	var replies []reply
	var wantPuts [][]byte
	var wantSubmits [][]uint32
	for _, name := range []string{"clear.stream", "triangle.stream"} {
		var lastID uint32
		for _, m := range loadRecording(t, name) {
			if m.Server {
				replies = append(replies, reply{lastID, m.Data})
				continue
			}
			lastID = binary.LittleEndian.Uint32(m.Data[4:8])
			input = append(input, m.Data...)
			body := m.Data[headerSize:]
			switch lastID {
			case proto.MsgTransferPut:
				wantPuts = append(wantPuts, body[transferBytes:])
			case proto.MsgSubmitCmd:
				words, err := proto.Words(body)
				if err != nil {
					t.Fatal(err)
				}
				wantSubmits = append(wantSubmits, words)
			}
		}
	}

	// The capability bytes come from the recorded replies. Both recordings must agree.
	bodies := map[uint32][]byte{}
	for _, r := range replies {
		if r.id != proto.MsgGetCaps && r.id != proto.MsgGetCaps2 {
			continue
		}
		body := r.data[headerSize:]
		if prev, ok := bodies[r.id]; ok && !bytes.Equal(prev, body) {
			t.Fatalf("caps reply with ID %d differs between the recordings", r.id)
		}
		bodies[r.id] = body
	}
	fb := &fakeBackend{v1: bodies[proto.MsgGetCaps], v2: bodies[proto.MsgGetCaps2]}
	writes, err := serveBytes(input, fb)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(writes) != len(replies) {
		t.Fatalf("got %d replies, want %d", len(writes), len(replies))
	}
	for i, r := range replies {
		if len(writes[i]) != len(r.data) {
			t.Errorf("reply %d (ID %d) has %d bytes, the recording has %d", i, r.id, len(writes[i]), len(r.data))
		}
		switch r.id {
		case proto.MsgGetCaps, proto.MsgResourceBusyWait, proto.MsgGetCaps2:
			if !bytes.Equal(writes[i], r.data) {
				t.Errorf("reply %d (ID %d) differs from the recording", i, r.id)
			}
		}
	}
	for _, c := range []struct {
		prefix string
		want   int
	}{
		{"caps", 4},
		{"create ", 3},
		{"unref ", 0},
		{"put ", 1},
		{"get ", 10},
		{"submit ", 2},
	} {
		if got := countPrefix(fb.calls, c.prefix); got != c.want {
			t.Errorf("%d %q calls, want %d", got, c.prefix, c.want)
		}
	}
	if len(fb.puts) != len(wantPuts) {
		t.Fatalf("got %d puts, want %d", len(fb.puts), len(wantPuts))
	}
	for i := range wantPuts {
		if !bytes.Equal(fb.puts[i], wantPuts[i]) {
			t.Errorf("put %d differs from the recording", i)
		}
	}
	if len(fb.submitted) != len(wantSubmits) {
		t.Fatalf("got %d submits, want %d", len(fb.submitted), len(wantSubmits))
	}
	for i := range wantSubmits {
		if !slices.Equal(fb.submitted[i], wantSubmits[i]) {
			t.Errorf("submit %d differs from the recording", i)
		}
	}
	if fb.closes != 1 {
		t.Errorf("Close called %d times, want 1", fb.closes)
	}
}

func TestServeTruncated(t *testing.T) {
	input, ends := clientBytes(loadRecording(t, "triangle.stream"))
	boundary := map[int]bool{0: true}
	for _, e := range ends {
		boundary[e] = true
	}
	for n := 0; n <= len(input); n++ {
		fb := newFake()
		done := make(chan error, 1)
		go func() {
			_, err := serveBytes(input[:n], fb)
			done <- err
		}()
		var err error
		select {
		case err = <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("prefix of %d bytes: Serve did not return within 2 seconds", n)
		}
		if boundary[n] != (err == nil) {
			t.Errorf("prefix of %d bytes: error = %v, want nil only at a message boundary", n, err)
		}
		if err != nil && !strings.HasPrefix(err.Error(), "vtest: ") {
			t.Errorf("prefix of %d bytes: error %q does not start with vtest: ", n, err)
		}
		if fb.closes != 1 {
			t.Errorf("prefix of %d bytes: Close called %d times, want 1", n, fb.closes)
		}
	}
}

func TestServeErrors(t *testing.T) {
	errBackend := errors.New("backend failed")
	cases := []struct {
		msg   string
		input []byte
		set   func(*fakeBackend)
		last  string // the last backend call, which ends with the error
	}{
		{
			msg:   "RESOURCE_CREATE",
			input: frame(10, proto.MsgResourceCreate, wordBytes(1, 2, 67, 10, 64, 64, 1, 1, 0, 0)),
			set:   func(f *fakeBackend) { f.errCreate = errBackend },
			last:  "create {1 2 67 10 64 64 1 1 0 0}",
		},
		{
			msg:   "RESOURCE_UNREF",
			input: frame(1, proto.MsgResourceUnref, wordBytes(7)),
			set:   func(f *fakeBackend) { f.errUnref = errBackend },
			last:  "unref 7",
		},
		{
			msg:   "TRANSFER_PUT",
			input: append(frame(putLength(1), proto.MsgTransferPut, transferBody(Transfer{Handle: 2, Size: 1})), 0x01),
			set:   func(f *fakeBackend) { f.errPut = errBackend },
			last:  "put {2 0 0 0 0 0 0 0 0 0 1} data=01",
		},
		{
			msg:   "TRANSFER_GET",
			input: frame(11, proto.MsgTransferGet, transferBody(Transfer{Handle: 2, Size: 4})),
			set:   func(f *fakeBackend) { f.errGet = errBackend },
			last:  "get {2 0 0 0 0 0 0 0 0 0 4}",
		},
		{
			msg:   "SUBMIT_CMD",
			input: frame(1, proto.MsgSubmitCmd, wordBytes(1)),
			set:   func(f *fakeBackend) { f.errSubmit = errBackend },
			last:  "submit [1]",
		},
	}
	for _, c := range cases {
		t.Run(c.msg, func(t *testing.T) {
			fb := newFake()
			c.set(fb)
			// A GET_CAPS after the failing request must not be read.
			input := append(slices.Clone(c.input), frame(0, proto.MsgGetCaps, nil)...)
			writes, err := serveBytes(input, fb)
			if !errors.Is(err, errBackend) {
				t.Fatalf("error = %v, want it to wrap %v", err, errBackend)
			}
			if prefix := "vtest: " + c.msg + ": "; !strings.HasPrefix(err.Error(), prefix) {
				t.Errorf("error = %q, want prefix %q", err, prefix)
			}
			if len(writes) != 0 {
				t.Errorf("wrote %d replies, want none", len(writes))
			}
			if n := len(fb.calls); n == 0 || fb.calls[n-1] != c.last {
				t.Errorf("calls = %q, want the last call %q", fb.calls, c.last)
			}
			if slices.Contains(fb.calls, "caps") {
				t.Errorf("calls after the error: %q", fb.calls)
			}
			if fb.closes != 1 {
				t.Errorf("Close called %d times, want 1", fb.closes)
			}
		})
	}

	t.Run("write fails", func(t *testing.T) {
		errWrite := errors.New("write failed")
		w := &scriptedWriter{err: errWrite}
		fb := newFake()
		input := append(frame(0, proto.MsgGetCaps, nil), frame(0, proto.MsgGetCaps2, nil)...)
		err := Serve(duplex{bytes.NewReader(input), w}, fb)
		if !errors.Is(err, errWrite) {
			t.Errorf("error = %v, want it to wrap %v", err, errWrite)
		}
		if w.calls != 1 {
			t.Errorf("Write called %d times, want 1", w.calls)
		}
		if !slices.Equal(fb.calls, []string{"caps"}) {
			t.Errorf("calls = %q, want only the first GET_CAPS", fb.calls)
		}
		if fb.closes != 1 {
			t.Errorf("Close called %d times, want 1", fb.closes)
		}
	})

	t.Run("short write", func(t *testing.T) {
		w := &scriptedWriter{short: true}
		fb := newFake()
		input := append(frame(0, proto.MsgGetCaps, nil), frame(0, proto.MsgGetCaps2, nil)...)
		err := Serve(duplex{bytes.NewReader(input), w}, fb)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Errorf("error = %v, want io.ErrShortWrite", err)
		}
		if w.calls != 1 {
			t.Errorf("Write called %d times, want 1", w.calls)
		}
		if fb.closes != 1 {
			t.Errorf("Close called %d times, want 1", fb.closes)
		}
	})

	t.Run("read fails", func(t *testing.T) {
		errRead := errors.New("read failed")
		r := &failReader{data: frame(0, proto.MsgGetCaps, nil), err: errRead}
		fb := newFake()
		err := Serve(duplex{r, io.Discard}, fb)
		if !errors.Is(err, errRead) {
			t.Errorf("error = %v, want it to wrap %v", err, errRead)
		}
		if fb.closes != 1 {
			t.Errorf("Close called %d times, want 1", fb.closes)
		}
	})
}

func TestServeLargeBody(t *testing.T) {
	const size = 3 << 20 // bytes of each body
	words := make([]uint32, size/4)
	for i := range words {
		words[i] = uint32(i)*2654435761 + 1
	}
	data := pattern(size, 5)
	put := frame(putLength(size), proto.MsgTransferPut, transferBody(Transfer{Handle: 2, Stride: size, W: size, H: 1, D: 1, Size: size}))
	input := frame(uint32(len(words)), proto.MsgSubmitCmd, wordBytes(words...))
	input = append(input, put...)
	input = append(input, data...)
	input = append(input, frame(0, proto.MsgGetCaps, nil)...)
	fb := newFake()
	writes, err := serveBytes(input, fb)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(fb.submitted) != 1 || !slices.Equal(fb.submitted[0], words) {
		t.Errorf("submitted words differ from the 3 MiB body")
	}
	if len(fb.puts) != 1 || !bytes.Equal(fb.puts[0], data) {
		t.Errorf("put data differs from the 3 MiB body")
	}
	if len(writes) != 1 || len(writes[0]) != headerSize+308 {
		t.Errorf("wrote %d replies, want one reply of %d bytes", len(writes), headerSize+308)
	}
	if fb.closes != 1 {
		t.Errorf("Close called %d times, want 1", fb.closes)
	}
}

func TestServeShortBody(t *testing.T) {
	cases := []struct {
		msg   string
		input []byte
	}{
		// Each header announces 64 MiB, and the stream ends after five bytes.
		{"SUBMIT_CMD", frame(maxSubmitWords, proto.MsgSubmitCmd, []byte("short"))},
		{"TRANSFER_PUT", append(frame(putLength(maxBody), proto.MsgTransferPut,
			transferBody(Transfer{Size: maxBody})), []byte("short")...)},
	}
	for _, c := range cases {
		t.Run(c.msg, func(t *testing.T) {
			fb := newFake()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := serveBytes(c.input, fb)
			runtime.ReadMemStats(&after)
			prefix := "vtest: " + c.msg + ": read body: "
			if err == nil || !strings.HasPrefix(err.Error(), prefix) || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("error = %v, want prefix %q wrapping io.ErrUnexpectedEOF", err, prefix)
			}
			if d := after.TotalAlloc - before.TotalAlloc; d > maxRefusedAlloc {
				t.Errorf("short body allocated %d bytes, want at most %d", d, maxRefusedAlloc)
			}
			if len(fb.calls) != 0 {
				t.Errorf("calls = %q, want none", fb.calls)
			}
			if fb.closes != 1 {
				t.Errorf("Close called %d times, want 1", fb.closes)
			}
		})
	}
}
