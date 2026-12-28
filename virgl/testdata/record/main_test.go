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

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

// conn pairs a scripted reader with a writer, so that a test sees each direction.
type conn struct {
	io.Reader
	io.Writer
}

// countWriter counts the bytes that it receives and keeps none of them.
type countWriter struct{ n int }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}

// frame returns a message header with a length word and an ID word.
func frame(length, id uint32) []byte {
	h := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(h[0:4], length)
	binary.LittleEndian.PutUint32(h[4:8], id)
	return h
}

// words returns the little-endian bytes of the values.
func words(values ...uint32) []byte {
	b := make([]byte, 4*len(values))
	for i, v := range values {
		binary.LittleEndian.PutUint32(b[4*i:], v)
	}
	return b
}

// transferBody returns the eleven words of a transfer request.
func transferBody(handle, word9, size uint32) []byte {
	w := make([]uint32, 11)
	w[0] = handle
	w[9] = word9
	w[10] = size
	return words(w...)
}

// join returns the concatenation of the parts.
func join(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// record returns one recording entry: the direction, the length, and the data.
func record(dir byte, data []byte) []byte {
	r := make([]byte, 5, 5+len(data))
	r[0] = dir
	binary.LittleEndian.PutUint32(r[1:5], uint32(len(data)))
	return append(r, data...)
}

// pattern returns n bytes that change when a read is shifted.
func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7) + seed
	}
	return b
}

// exchange holds the output of one relay call.
type exchange struct {
	toServer []byte
	toClient []byte
	records  []byte
	err      error
}

// relayBytes runs relay over scripted bytes and returns what it wrote.
func relayBytes(clientIn, serverIn, caps []byte) exchange {
	var toServer, toClient, out bytes.Buffer
	client := conn{Reader: bytes.NewReader(clientIn), Writer: &toClient}
	server := conn{Reader: bytes.NewReader(serverIn), Writer: &toServer}
	err := relay(client, server, &out, caps)
	return exchange{
		toServer: toServer.Bytes(),
		toClient: toClient.Bytes(),
		records:  out.Bytes(),
		err:      err,
	}
}

func TestRelayRecordsEachMessage(t *testing.T) {
	createRenderer := join(frame(5, 8), []byte("ggfx\x00"))
	caps2Reply := join(words(6, 2), pattern(5, 1))
	caps1Reply := join(words(309, 1), pattern(308, 2))
	busyWait := join(frame(2, 7), words(5, 1))
	busyReply := words(1, 7, 0)
	transferGet := join(frame(11, 4), transferBody(42, 1, 6))
	transferReply := pattern(6, 3)
	transferPut := join(frame(13, 5), transferBody(42, 0, 5), pattern(5, 4))
	trailer := join(frame(1, 3), words(9))
	resourceCreate := join(frame(10, 2), pattern(40, 5))
	submit := join(frame(3, 6), pattern(12, 6))

	tests := []struct {
		name     string
		client   []byte
		server   []byte
		toServer []byte
		toClient []byte
		records  []byte
	}{
		{
			name:     "create renderer (8)",
			client:   createRenderer,
			toServer: createRenderer,
			records:  record(0, createRenderer),
		},
		{
			name:     "caps 2 (9)",
			client:   frame(0, 9),
			server:   caps2Reply,
			toServer: frame(0, 9),
			toClient: caps2Reply,
			records:  join(record(0, frame(0, 9)), record(1, caps2Reply)),
		},
		{
			name:     "caps (1)",
			client:   frame(0, 1),
			server:   caps1Reply,
			toServer: frame(0, 1),
			toClient: caps1Reply,
			records:  join(record(0, frame(0, 1)), record(1, caps1Reply)),
		},
		{
			name:     "busy wait (7)",
			client:   busyWait,
			server:   busyReply,
			toServer: busyWait,
			toClient: busyReply,
			records:  join(record(0, busyWait), record(1, busyReply)),
		},
		{
			name:     "resource create (2)",
			client:   resourceCreate,
			toServer: resourceCreate,
			records:  record(0, resourceCreate),
		},
		{
			name:     "resource unref (3)",
			client:   trailer,
			toServer: trailer,
			records:  record(0, trailer),
		},
		{
			name:     "transfer get (4) reads word 10, not word 9",
			client:   transferGet,
			server:   transferReply,
			toServer: transferGet,
			toClient: transferReply,
			records:  join(record(0, transferGet), record(1, transferReply)),
		},
		{
			name:     "transfer get (4) of zero bytes",
			client:   join(frame(11, 4), transferBody(42, 0, 0)),
			toServer: join(frame(11, 4), transferBody(42, 0, 0)),
			records:  join(record(0, join(frame(11, 4), transferBody(42, 0, 0))), record(1, nil)),
		},
		{
			name:     "transfer put (5) with a size that is not a multiple of 4",
			client:   join(transferPut, trailer),
			toServer: join(transferPut, trailer),
			records:  join(record(0, transferPut), record(0, trailer)),
		},
		{
			name:     "submit (6)",
			client:   submit,
			toServer: submit,
			records:  record(0, submit),
		},
		{
			name:     "ping (10) is dropped and the busy wait after it is relayed",
			client:   join(frame(0, 10), busyWait),
			server:   busyReply,
			toServer: busyWait,
			toClient: busyReply,
			records:  join(record(0, busyWait), record(1, busyReply)),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := relayBytes(tc.client, tc.server, nil)
			if got.err != nil {
				t.Fatalf("relay: %v", got.err)
			}
			if !bytes.Equal(got.toServer, tc.toServer) {
				t.Errorf("bytes to server:\n got %x\nwant %x", got.toServer, tc.toServer)
			}
			if !bytes.Equal(got.toClient, tc.toClient) {
				t.Errorf("bytes to client:\n got %x\nwant %x", got.toClient, tc.toClient)
			}
			if !bytes.Equal(got.records, tc.records) {
				t.Errorf("records:\n got %x\nwant %x", got.records, tc.records)
			}
		})
	}
}

func TestRelayReplacesCaps2Body(t *testing.T) {
	caps := pattern(40, 1)
	reply := join(words(41, 2), pattern(40, 9))
	got := relayBytes(frame(0, 9), reply, caps)
	if got.err != nil {
		t.Fatalf("relay: %v", got.err)
	}
	want := join(words(41, 2), caps)
	if !bytes.Equal(got.toClient, want) {
		t.Errorf("client reply:\n got %x\nwant %x", got.toClient, want)
	}
	wantRecords := join(record(0, frame(0, 9)), record(1, want))
	if !bytes.Equal(got.records, wantRecords) {
		t.Errorf("records:\n got %x\nwant %x", got.records, wantRecords)
	}
}

func TestRelayReplacesCaps1WithFirst308Bytes(t *testing.T) {
	caps := pattern(400, 1)
	reply := join(words(309, 1), pattern(308, 9))
	got := relayBytes(frame(0, 1), reply, caps)
	if got.err != nil {
		t.Fatalf("relay: %v", got.err)
	}
	want := join(words(309, 1), caps[:308])
	if !bytes.Equal(got.toClient, want) {
		t.Errorf("client reply:\n got %x\nwant %x", got.toClient, want)
	}
	wantRecords := join(record(0, frame(0, 1)), record(1, want))
	if !bytes.Equal(got.records, wantRecords) {
		t.Errorf("records:\n got %x\nwant %x", got.records, wantRecords)
	}
}

func TestRelayCapsSizeMismatchNamesBothSizes(t *testing.T) {
	caps := pattern(40, 1)
	reply := join(words(37, 2), pattern(36, 9))
	got := relayBytes(frame(0, 9), reply, caps)
	if got.err == nil {
		t.Fatal("relay accepted a caps file of another size")
	}
	for _, want := range []string{"40 bytes", "36 bytes"} {
		if !strings.Contains(got.err.Error(), want) {
			t.Errorf("error %q does not contain %q", got.err, want)
		}
	}
}

func TestRelayCapsFileShorterThanV1IsAnError(t *testing.T) {
	reply := join(words(309, 1), pattern(308, 9))
	got := relayBytes(frame(0, 1), reply, pattern(100, 1))
	if got.err == nil {
		t.Fatal("relay accepted a caps file shorter than 308 bytes")
	}
}

func TestRelayRejectsBodyAbove64MiB(t *testing.T) {
	const limit = 64 << 20
	tests := []struct {
		name   string
		client []byte
	}{
		{"submit with 64 MiB plus 4 bytes", frame(limit/4+1, 6)},
		{"create renderer with 64 MiB plus 1 byte", frame(limit+1, 8)},
		{"transfer put with 64 MiB plus 1 byte", join(frame(11, 5), transferBody(42, 0, limit+1))},
		{"transfer get reply with 64 MiB plus 1 byte", join(frame(11, 4), transferBody(42, 0, limit+1))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := relayBytes(tc.client, nil, nil)
			if !errors.Is(got.err, errTooLarge) {
				t.Errorf("error %v, want errTooLarge", got.err)
			}
		})
	}
}

func TestRelayAcceptsBodyAt64MiB(t *testing.T) {
	const limit = 64 << 20
	client := join(frame(limit/4, 6), make([]byte, limit))
	var server countWriter
	err := relay(
		conn{Reader: bytes.NewReader(client), Writer: io.Discard},
		conn{Reader: bytes.NewReader(nil), Writer: &server},
		io.Discard,
		nil,
	)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	if server.n != headerSize+limit {
		t.Errorf("server received %d bytes, want %d", server.n, headerSize+limit)
	}
}

func TestRelayClientClosesBetweenMessages(t *testing.T) {
	busyWait := join(frame(2, 7), words(5, 1))
	got := relayBytes(busyWait, words(1, 7, 0), nil)
	if got.err != nil {
		t.Fatalf("relay: %v", got.err)
	}
	if !bytes.Equal(got.toClient, words(1, 7, 0)) {
		t.Errorf("client reply: got %x", got.toClient)
	}
}

func TestRelayClientClosesInsideHeader(t *testing.T) {
	got := relayBytes(frame(2, 7)[:5], nil, nil)
	if !errors.Is(got.err, io.ErrUnexpectedEOF) {
		t.Errorf("error %v, want io.ErrUnexpectedEOF", got.err)
	}
}

func TestRelayClientClosesInsideBody(t *testing.T) {
	got := relayBytes(join(frame(2, 7), words(5)), words(1, 7, 0), nil)
	if !errors.Is(got.err, io.ErrUnexpectedEOF) {
		t.Errorf("error %v, want io.ErrUnexpectedEOF", got.err)
	}
}

func TestRelayServerClosesEarly(t *testing.T) {
	client := join(frame(2, 7), words(5, 1))
	t.Run("partial reply", func(t *testing.T) {
		got := relayBytes(client, words(1, 7, 0)[:8], nil)
		if !errors.Is(got.err, io.ErrUnexpectedEOF) {
			t.Errorf("error %v, want io.ErrUnexpectedEOF", got.err)
		}
	})
	t.Run("no reply", func(t *testing.T) {
		got := relayBytes(client, nil, nil)
		if got.err == nil {
			t.Error("relay returned nil after the server closed")
		}
	})
}

func TestRelayTransferGetNeedsSizeWord(t *testing.T) {
	got := relayBytes(join(frame(9, 4), pattern(36, 1)), nil, nil)
	if got.err == nil {
		t.Fatal("relay accepted a transfer get body without word 10")
	}
}
