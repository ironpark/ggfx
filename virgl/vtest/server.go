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

// Package vtest serves the vtest socket protocol of virgl, protocol version 0.
//
// Each message starts with two little-endian words: the length and the ID.
// The length counts words, except for CREATE_RENDERER, which counts bytes.
// The server writes each reply with one Write call.
package vtest

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/ironpark/ggfx/virgl/proto"
)

// Backend receives decoded requests of one connection.
type Backend interface {
	Caps() (v1, v2 []byte)
	CreateResource(r ResourceArgs) error
	UnrefResource(handle uint32) error
	Put(t Transfer, data []byte) error
	Get(t Transfer) ([]byte, error)
	Submit(words []uint32) error
	Close()
}

// ResourceArgs holds the words of RESOURCE_CREATE in wire order.
type ResourceArgs struct {
	Handle, Target, Format, Bind, Width, Height, Depth, ArraySize, LastLevel, Samples uint32
}

// Transfer holds the words of TRANSFER_GET and TRANSFER_PUT in wire order.
// Size is the number of data bytes.
type Transfer struct {
	Handle, Level, Stride, LayerStride uint32
	X, Y, Z, W, H, D                   uint32
	Size                               uint32
}

const (
	headerSize     = 8        // length word and ID word
	readBufferSize = 64 << 10 // size of the read buffer
	chunkSize      = 1 << 20  // largest body that takes one allocation
	maxBody        = 64 << 20 // largest transfer or submit body in bytes
	maxSubmitWords = maxBody / 4
	maxRenderer    = 4096 // largest CREATE_RENDERER length in bytes
	createWords    = 10
	transferWords  = 11
)

// Serve reads messages from rw and passes each request to b. It returns nil
// when the client closes between two messages. It calls b.Close once before
// it returns. It does not close rw.
func Serve(rw io.ReadWriter, b Backend) error {
	defer b.Close()
	s := &session{r: bufio.NewReaderSize(rw, readBufferSize), w: rw, b: b}
	return s.run()
}

// session holds the state of one connection.
type session struct {
	r *bufio.Reader
	w io.Writer
	b Backend
}

// run serves messages until the client closes between two messages.
func (s *session) run() error {
	var hdr [headerSize]byte
	for {
		if _, err := io.ReadFull(s.r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("vtest: read header: %w", err)
		}
		length := binary.LittleEndian.Uint32(hdr[0:4])
		id := binary.LittleEndian.Uint32(hdr[4:8])
		if err := s.message(id, length); err != nil {
			return err
		}
	}
}

// message serves one message with the given ID and length.
func (s *session) message(id, length uint32) error {
	name := msgName(id)
	switch id {
	case proto.MsgGetCaps:
		return s.caps(name, 1, length)
	case proto.MsgResourceCreate:
		return s.resourceCreate(name, length)
	case proto.MsgResourceUnref:
		return s.resourceUnref(name, length)
	case proto.MsgTransferGet:
		return s.transferGet(name, length)
	case proto.MsgTransferPut:
		return s.transferPut(name, length)
	case proto.MsgSubmitCmd:
		return s.submit(name, length)
	case proto.MsgResourceBusyWait:
		return s.busyWait(name, length)
	case proto.MsgCreateRenderer:
		return s.renderer(name, length)
	case proto.MsgGetCaps2:
		return s.caps(name, 2, length)
	case proto.MsgPingProtocolVersion:
		return wantLength(name, length, 0)
	default:
		return fmt.Errorf("vtest: %s: unknown ID", name)
	}
}

// caps answers GET_CAPS (version 1) and GET_CAPS2 (version 2). The reply
// header holds the length of the capability bytes plus 1, then the version.
func (s *session) caps(name string, version, length uint32) error {
	if err := wantLength(name, length, 0); err != nil {
		return err
	}
	v1, v2 := s.b.Caps()
	body := v1
	if version == 2 {
		body = v2
	}
	return s.reply(name, append(wordBytes(uint32(len(body))+1, version), body...))
}

// resourceCreate reads RESOURCE_CREATE and passes it to the backend.
func (s *session) resourceCreate(name string, length uint32) error {
	if err := wantLength(name, length, createWords); err != nil {
		return err
	}
	body, err := readN(s.r, 4*createWords)
	if err != nil {
		return bodyError(name, err)
	}
	args := ResourceArgs{
		Handle:    wordAt(body, 0),
		Target:    wordAt(body, 1),
		Format:    wordAt(body, 2),
		Bind:      wordAt(body, 3),
		Width:     wordAt(body, 4),
		Height:    wordAt(body, 5),
		Depth:     wordAt(body, 6),
		ArraySize: wordAt(body, 7),
		LastLevel: wordAt(body, 8),
		Samples:   wordAt(body, 9),
	}
	if err := s.b.CreateResource(args); err != nil {
		return backendError(name, err)
	}
	return nil
}

// resourceUnref reads RESOURCE_UNREF and passes the handle to the backend.
func (s *session) resourceUnref(name string, length uint32) error {
	if err := wantLength(name, length, 1); err != nil {
		return err
	}
	body, err := readN(s.r, 4)
	if err != nil {
		return bodyError(name, err)
	}
	if err := s.b.UnrefResource(wordAt(body, 0)); err != nil {
		return backendError(name, err)
	}
	return nil
}

// transferGet reads TRANSFER_GET, and it writes the bytes that the backend returns.
func (s *session) transferGet(name string, length uint32) error {
	if err := wantLength(name, length, transferWords); err != nil {
		return err
	}
	t, err := s.readTransfer(name)
	if err != nil {
		return err
	}
	if t.Size > maxBody {
		return fmt.Errorf("vtest: %s: size %d is above 64 MiB", name, t.Size)
	}
	data, err := s.b.Get(t)
	if err != nil {
		return backendError(name, err)
	}
	if uint64(len(data)) != uint64(t.Size) {
		return fmt.Errorf("vtest: %s: backend returned %d bytes, want %d", name, len(data), t.Size)
	}
	if len(data) == 0 {
		return nil
	}
	return s.reply(name, data)
}

// transferPut reads TRANSFER_PUT. The data follows the transfer words without padding.
func (s *session) transferPut(name string, length uint32) error {
	if length < transferWords {
		return fmt.Errorf("vtest: %s: length %d, want at least %d", name, length, transferWords)
	}
	// The size is in the transfer words, so these words are read before the length is verified.
	t, err := s.readTransfer(name)
	if err != nil {
		return err
	}
	want := transferWords + (uint64(t.Size)+3)/4
	if uint64(length) != want {
		return fmt.Errorf("vtest: %s: length %d, want %d for size %d", name, length, want, t.Size)
	}
	if t.Size > maxBody {
		return fmt.Errorf("vtest: %s: size %d is above 64 MiB", name, t.Size)
	}
	data, err := readN(s.r, uint64(t.Size))
	if err != nil {
		return bodyError(name, err)
	}
	if err := s.b.Put(t, data); err != nil {
		return backendError(name, err)
	}
	return nil
}

// submit reads SUBMIT_CMD and passes its words to the backend.
func (s *session) submit(name string, length uint32) error {
	if length > maxSubmitWords {
		return fmt.Errorf("vtest: %s: length %d, want at most %d", name, length, maxSubmitWords)
	}
	body, err := readN(s.r, 4*uint64(length))
	if err != nil {
		return bodyError(name, err)
	}
	words, err := proto.Words(body)
	if err != nil {
		return fmt.Errorf("vtest: %s: %w", name, err)
	}
	if err := s.b.Submit(words); err != nil {
		return backendError(name, err)
	}
	return nil
}

// busyWait answers RESOURCE_BUSY_WAIT with "not busy". The handle and the flags are ignored.
func (s *session) busyWait(name string, length uint32) error {
	if err := wantLength(name, length, 2); err != nil {
		return err
	}
	if _, err := readN(s.r, 8); err != nil {
		return bodyError(name, err)
	}
	return s.reply(name, wordBytes(1, 7, 0))
}

// renderer reads CREATE_RENDERER. The server reads the name and does not use it.
func (s *session) renderer(name string, length uint32) error {
	if length < 1 || length > maxRenderer {
		return fmt.Errorf("vtest: %s: length %d, want 1 to %d", name, length, maxRenderer)
	}
	if _, err := readN(s.r, uint64(length)); err != nil {
		return bodyError(name, err)
	}
	return nil
}

// readTransfer reads the eleven words of a transfer.
func (s *session) readTransfer(name string) (Transfer, error) {
	body, err := readN(s.r, transferWords*4)
	if err != nil {
		return Transfer{}, bodyError(name, err)
	}
	return decodeTransfer(body), nil
}

// reply writes one reply with one Write call. A short write without an error
// returns io.ErrShortWrite.
func (s *session) reply(name string, p []byte) error {
	n, err := s.w.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("vtest: %s: write reply: %w", name, err)
	}
	return nil
}

// decodeTransfer reads the eleven words of a transfer.
func decodeTransfer(b []byte) Transfer {
	return Transfer{
		Handle:      wordAt(b, 0),
		Level:       wordAt(b, 1),
		Stride:      wordAt(b, 2),
		LayerStride: wordAt(b, 3),
		X:           wordAt(b, 4),
		Y:           wordAt(b, 5),
		Z:           wordAt(b, 6),
		W:           wordAt(b, 7),
		H:           wordAt(b, 8),
		D:           wordAt(b, 9),
		Size:        wordAt(b, 10),
	}
}

// readN reads exactly n bytes. The caller must limit n to maxBody. A body of up
// to chunkSize bytes takes one allocation. A larger body grows while its data
// arrives, so a false length does not allocate at once.
func readN(r io.Reader, n uint64) ([]byte, error) {
	if n <= chunkSize {
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
	buf := make([]byte, 0, chunkSize)
	for uint64(len(buf)) < n {
		have := len(buf)
		k := int(min(n-uint64(have), chunkSize))
		if cap(buf)-have < k {
			buf = growBuffer(buf, have+k, int(n))
		}
		buf = buf[:have+k]
		if _, err := io.ReadFull(r, buf[have:]); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// growBuffer copies buf into a larger slice. The capacity is at least need and
// at most limit. The capacity doubles when that is enough.
func growBuffer(buf []byte, need, limit int) []byte {
	c := min(max(2*cap(buf), need), limit)
	grown := make([]byte, len(buf), c)
	copy(grown, buf)
	return grown
}

// wantLength returns an error when a header length is not the expected one.
func wantLength(name string, got, want uint32) error {
	if got != want {
		return fmt.Errorf("vtest: %s: length %d, want %d", name, got, want)
	}
	return nil
}

// bodyError wraps a read error of the body of a message.
func bodyError(name string, err error) error {
	return fmt.Errorf("vtest: %s: read body: %w", name, err)
}

// backendError wraps an error of the backend. The error ends Serve.
func backendError(name string, err error) error {
	return fmt.Errorf("vtest: %s: %w", name, err)
}

// msgName returns the name of a message without the prefix VCMD_. It returns
// "message N" for an ID that the protocol does not define here.
func msgName(id uint32) string {
	switch id {
	case proto.MsgGetCaps:
		return "GET_CAPS"
	case proto.MsgResourceCreate:
		return "RESOURCE_CREATE"
	case proto.MsgResourceUnref:
		return "RESOURCE_UNREF"
	case proto.MsgTransferGet:
		return "TRANSFER_GET"
	case proto.MsgTransferPut:
		return "TRANSFER_PUT"
	case proto.MsgSubmitCmd:
		return "SUBMIT_CMD"
	case proto.MsgResourceBusyWait:
		return "RESOURCE_BUSY_WAIT"
	case proto.MsgCreateRenderer:
		return "CREATE_RENDERER"
	case proto.MsgGetCaps2:
		return "GET_CAPS2"
	case proto.MsgPingProtocolVersion:
		return "PING_PROTOCOL_VERSION"
	}
	return fmt.Sprintf("message %d", id)
}

// wordAt returns word i of b. The caller must ensure that b holds the word.
func wordAt(b []byte, i int) uint32 {
	return binary.LittleEndian.Uint32(b[4*i:])
}

// wordBytes returns the little-endian bytes of words.
func wordBytes(words ...uint32) []byte {
	b := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	return b
}
