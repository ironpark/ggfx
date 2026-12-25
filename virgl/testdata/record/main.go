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

// Command recorder relays one vtest connection and writes every message to a file.
//
// The file holds records. Each record has one byte of direction (0 for a
// client message, 1 for a server reply), a little-endian u32 length, and the
// bytes. A client record holds the 8-byte header and the body.
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
)

const (
	headerSize = 8 // length word and ID word
	maxBody    = 64 << 20

	cmdGetCaps             = 1
	cmdTransferGet         = 4
	cmdTransferPut         = 5
	cmdBusyWait            = 7
	cmdCreateRenderer      = 8
	cmdGetCaps2            = 9
	cmdPingProtocolVersion = 10

	transferFixedSize = 44 // eleven words before the data
	transferSizeWord  = 10 // index of the data size word
	busyWaitReplySize = 12 // header and one word
	capsV1Size        = 308

	dirClient = 0
	dirServer = 1
)

// errTooLarge marks a message or a reply above maxBody.
var errTooLarge = errors.New("message above 64 MiB")

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "recorder: %v\n", err)
		os.Exit(1)
	}
}

// run parses the flags and records one connection. It closes the file on every path.
func run(args []string) error {
	flags := flag.NewFlagSet("recorder", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	listen := flags.String("listen", "/tmp/.virgl_test", "socket that the client connects to")
	server := flags.String("server", "/tmp/.virgl_real", "socket of the real virgl_test_server")
	outPath := flags.String("out", "", "recording file (required)")
	capsPath := flags.String("caps", "", "file with the replacement capability bytes (optional)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("missing -out")
	}
	var caps []byte
	if *capsPath != "" {
		data, err := os.ReadFile(*capsPath)
		if err != nil {
			return err
		}
		caps = data
	}
	file, err := os.Create(*outPath)
	if err != nil {
		return err
	}
	buf := bufio.NewWriter(file)
	relayErr := serve(*listen, *server, buf, caps)
	flushErr := buf.Flush()
	closeErr := file.Close()
	return firstError(relayErr, flushErr, closeErr)
}

// serve accepts one client on the listen socket and relays it to the server socket.
func serve(listen, server string, out io.Writer, caps []byte) error {
	if err := os.Remove(listen); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	client, err := ln.Accept()
	if err != nil {
		return fmt.Errorf("accept: %w", err)
	}
	defer client.Close()
	srv, err := net.Dial("unix", server)
	if err != nil {
		return fmt.Errorf("connect to server: %w", err)
	}
	defer srv.Close()
	return relay(client, srv, out, caps)
}

// relay copies one connection between the client and the server and records each message.
// It returns nil when the client closes between two messages.
// The caps bytes replace the body of the GET_CAPS2 reply and the GET_CAPS reply when they are not nil.
func relay(client, server io.ReadWriter, out io.Writer, caps []byte) error {
	var hdr [headerSize]byte
	for {
		if _, err := io.ReadFull(client, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read client header: %w", err)
		}
		id := binary.LittleEndian.Uint32(hdr[4:8])
		body, err := readClientBody(client, hdr[:])
		if err != nil {
			return fmt.Errorf("read client message %d: %w", id, err)
		}
		if id == cmdPingProtocolVersion {
			// The server never sees the ping, so the client uses protocol version 0.
			continue
		}
		msg := make([]byte, 0, headerSize+len(body))
		msg = append(msg, hdr[:]...)
		msg = append(msg, body...)
		if _, err := server.Write(msg); err != nil {
			return fmt.Errorf("forward client message %d: %w", id, err)
		}
		if err := writeRecord(out, dirClient, msg); err != nil {
			return fmt.Errorf("record client message %d: %w", id, err)
		}
		reply, hasReply, err := readReply(server, id, msg, caps)
		if err != nil {
			return fmt.Errorf("read reply to message %d: %w", id, err)
		}
		if !hasReply {
			continue
		}
		if _, err := client.Write(reply); err != nil {
			return fmt.Errorf("send reply to message %d: %w", id, err)
		}
		if err := writeRecord(out, dirServer, reply); err != nil {
			return fmt.Errorf("record reply to message %d: %w", id, err)
		}
	}
}

// readClientBody reads the body of a client message whose header is hdr.
func readClientBody(r io.Reader, hdr []byte) ([]byte, error) {
	length := binary.LittleEndian.Uint32(hdr[0:4])
	switch binary.LittleEndian.Uint32(hdr[4:8]) {
	case cmdCreateRenderer:
		return readN(r, uint64(length))
	case cmdTransferPut:
		fixed, err := readN(r, transferFixedSize)
		if err != nil {
			return nil, err
		}
		size, err := transferSize(fixed)
		if err != nil {
			return nil, err
		}
		data, err := readN(r, size)
		if err != nil {
			return nil, err
		}
		return append(fixed, data...), nil
	default:
		return readN(r, 4*uint64(length))
	}
}

// readReply reads the reply that the server sends for a forwarded request.
// It returns false when the request has no reply.
func readReply(server io.Reader, id uint32, request, caps []byte) ([]byte, bool, error) {
	switch id {
	case cmdGetCaps:
		reply, err := readCaps1(server, caps)
		return reply, true, err
	case cmdGetCaps2:
		reply, err := readCaps2(server, caps)
		return reply, true, err
	case cmdBusyWait:
		reply, err := readN(server, busyWaitReplySize)
		return reply, true, err
	case cmdTransferGet:
		size, err := transferSize(request[headerSize:])
		if err != nil {
			return nil, true, err
		}
		reply, err := readN(server, size)
		return reply, true, err
	}
	return nil, false, nil
}

// readCaps1 reads the GET_CAPS reply: a header and 308 bytes of capability set 1.
func readCaps1(server io.Reader, caps []byte) ([]byte, error) {
	head, err := readN(server, headerSize)
	if err != nil {
		return nil, err
	}
	body, err := readN(server, capsV1Size)
	if err != nil {
		return nil, err
	}
	if caps != nil {
		if len(caps) < capsV1Size {
			return nil, fmt.Errorf("caps file holds %d bytes, want at least %d", len(caps), capsV1Size)
		}
		copy(body, caps[:capsV1Size])
	}
	return append(head, body...), nil
}

// readCaps2 reads the GET_CAPS2 reply: a header whose length word is the body length plus 1.
func readCaps2(server io.Reader, caps []byte) ([]byte, error) {
	head, err := readN(server, headerSize)
	if err != nil {
		return nil, err
	}
	word := binary.LittleEndian.Uint32(head[0:4])
	if word == 0 {
		return nil, errors.New("caps 2 reply has length word 0")
	}
	body, err := readN(server, uint64(word-1))
	if err != nil {
		return nil, err
	}
	if caps != nil {
		if len(caps) != len(body) {
			return nil, fmt.Errorf("caps file holds %d bytes, the server sent %d bytes", len(caps), len(body))
		}
		copy(body, caps)
	}
	return append(head, body...), nil
}

// transferSize returns word 10 of a transfer body. That word is the size of the data.
func transferSize(body []byte) (uint64, error) {
	if len(body) < transferFixedSize {
		return 0, fmt.Errorf("transfer body holds %d bytes, want %d", len(body), transferFixedSize)
	}
	return uint64(binary.LittleEndian.Uint32(body[4*transferSizeWord:])), nil
}

// readN reads exactly n bytes. It refuses a size above maxBody before it allocates.
func readN(r io.Reader, n uint64) ([]byte, error) {
	if n > maxBody {
		return nil, fmt.Errorf("%w: %d bytes", errTooLarge, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// writeRecord writes one record: the direction, the length, and the data.
func writeRecord(out io.Writer, dir byte, data []byte) error {
	var head [5]byte
	head[0] = dir
	binary.LittleEndian.PutUint32(head[1:5], uint32(len(data)))
	if _, err := out.Write(head[:]); err != nil {
		return err
	}
	_, err := out.Write(data)
	return err
}

// firstError returns the first error that is not nil.
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
