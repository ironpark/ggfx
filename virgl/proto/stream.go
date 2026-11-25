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

package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

// Message is one record of a recording.
type Message struct {
	Server bool   // true for a reply of the server, false for a client message
	Data   []byte // the bytes of the record
}

const (
	recordHeaderSize = 5        // direction byte and length word
	maxRecordSize    = 64 << 20 // largest record in bytes
)

var errRecordTooLarge = errors.New("above 64 MiB")

// Next splits the first command from words.
//
// The header word holds the command in bits 0 to 7, the object in bits 8 to 15,
// and the payload length in bits 16 to 31. args holds the payload, and rest
// holds the words after it. Both share the memory of words. The capacity of
// args ends with the payload, so an append to args cannot change rest.
func Next(words []uint32) (cmd, obj uint8, args, rest []uint32, err error) {
	if len(words) == 0 {
		return 0, 0, nil, nil, errors.New("proto: no header word")
	}
	header := words[0]
	cmd = uint8(header)
	obj = uint8(header >> 8)
	n := int(header >> 16)
	avail := len(words) - 1
	if n > avail {
		return 0, 0, nil, nil, fmt.Errorf("proto: %s declares %d words, %d remain", CmdName(cmd), n, avail)
	}
	end := 1 + n
	return cmd, obj, words[1:end:end], words[end:], nil
}

// Words converts little-endian bytes to words. The length must be a multiple of 4.
func Words(b []byte) ([]uint32, error) {
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("proto: length %d is not a multiple of 4", len(b))
	}
	w := make([]uint32, len(b)/4)
	for i := range w {
		w[i] = binary.LittleEndian.Uint32(b[4*i:])
	}
	return w, nil
}

// ReadStream reads a recording file. It reads the whole file into memory, and
// each Message.Data shares that memory. Records above 64 MiB are an error.
func ReadStream(path string) ([]Message, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("proto: read recording: %w", err)
	}
	msgs := []Message{}
	for off := 0; off < len(data); {
		if len(data)-off < recordHeaderSize {
			return nil, fmt.Errorf("proto: record at offset %d: header cut after %d bytes", off, len(data)-off)
		}
		dir := data[off]
		if dir > 1 {
			return nil, fmt.Errorf("proto: record at offset %d: direction %d is not 0 or 1", off, dir)
		}
		n := uint64(binary.LittleEndian.Uint32(data[off+1 : off+recordHeaderSize]))
		if n > maxRecordSize {
			return nil, fmt.Errorf("proto: record at offset %d: length %d: %w", off, n, errRecordTooLarge)
		}
		start := off + recordHeaderSize
		if n > uint64(len(data)-start) {
			return nil, fmt.Errorf("proto: record at offset %d: body cut: length %d, %d bytes remain", off, n, len(data)-start)
		}
		end := start + int(n)
		msgs = append(msgs, Message{Server: dir == 1, Data: data[start:end:end]})
		off = end
	}
	return msgs, nil
}
