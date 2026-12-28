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

//go:build windows || darwin || (linux && (amd64 || arm64))

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Parts of the vtest protocol that the tests use.
const (
	idGetCaps     = 1       // GET_CAPS, no words
	idTransferGet = 4       // TRANSFER_GET, 11 words
	capsReplySize = 8 + 308 // header and capability set 1 of GET_CAPS
)

const (
	waitLimit  = 5 * time.Second // longest wait of a test for an event
	writeChunk = 16              // bytes of one write in TestServeTwoConnections
)

// record is one record of a recording: a client message or a server reply.
type record struct {
	server bool
	id     uint32 // ID of a client message
	data   []byte
}

// readRecording parses a recording of virgl/testdata/limited. Each record is one direction byte, a
// little-endian length word, and the bytes.
func readRecording(t *testing.T, name string) []record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "limited", name))
	if err != nil {
		t.Fatal(err)
	}
	var recs []record
	for off := 0; off < len(data); {
		if len(data)-off < 5 {
			t.Fatalf("%s: record at offset %d: header cut", name, off)
		}
		dir := data[off]
		if dir > 1 {
			t.Fatalf("%s: record at offset %d: direction %d", name, off, dir)
		}
		n := int(binary.LittleEndian.Uint32(data[off+1:]))
		start := off + 5
		if n > len(data)-start {
			t.Fatalf("%s: record at offset %d: body of %d bytes is cut", name, off, n)
		}
		r := record{server: dir == 1, data: data[start : start+n]}
		if !r.server {
			if n < 8 {
				t.Fatalf("%s: record at offset %d: client message of %d bytes", name, off, n)
			}
			r.id = binary.LittleEndian.Uint32(r.data[4:8])
		}
		recs = append(recs, r)
		off = start + n
	}
	return recs
}

// clientBytes returns the client messages of recs, in order, as one request stream.
func clientBytes(recs []record) []byte {
	var b []byte
	for _, r := range recs {
		if !r.server {
			b = append(b, r.data...)
		}
	}
	return b
}

// dial opens a connection to addr. The connection closes at the end of the test.
func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*net.TCPConn)
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// send writes b to conn.
func send(t *testing.T, conn *net.TCPConn, b []byte) {
	t.Helper()
	if _, err := conn.Write(b); err != nil {
		t.Fatalf("write %d bytes: %v", len(b), err)
	}
}

// verifyReplies reads one reply for each server record of recs, with the size of the record. Each
// TRANSFER_GET reply must equal the recorded bytes with the given tolerance.
func verifyReplies(t *testing.T, conn io.Reader, recs []record, tolerance int) {
	t.Helper()
	var req uint32
	for i, r := range recs {
		if !r.server {
			req = r.id
			continue
		}
		got := make([]byte, len(r.data))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("reply %d to request %d: read %d bytes: %v", i, req, len(got), err)
		}
		if req != idTransferGet {
			continue
		}
		for j := range got {
			if d := int(got[j]) - int(r.data[j]); d < -tolerance || d > tolerance {
				t.Errorf("reply %d byte %d: got %d, want %d with a tolerance of %d", i, j, got[j], r.data[j], tolerance)
			}
		}
	}
}

// finish closes the request side of conn. It verifies that the server sends nothing after the last reply.
func finish(t *testing.T, conn *net.TCPConn) {
	t.Helper()
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read after the last reply: %v", err)
	}
	if len(rest) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(rest))
	}
}

// getCaps sends GET_CAPS and reads the header of the reply and its capability set 1.
func getCaps(conn *net.TCPConn) error {
	if _, err := conn.Write([]byte{0, 0, 0, 0, idGetCaps, 0, 0, 0}); err != nil {
		return err
	}
	reply := make([]byte, capsReplySize)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	if length, id := binary.LittleEndian.Uint32(reply[0:4]), binary.LittleEndian.Uint32(reply[4:8]); length != 309 || id != 1 {
		return fmt.Errorf("GET_CAPS header: length %d, version %d", length, id)
	}
	return nil
}

// lineLog collects the log lines of a server. It is safe for concurrent use.
type lineLog struct {
	mu    sync.Mutex
	lines []string
}

// add appends one line.
func (l *lineLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

// find returns the first line that starts with prefix.
func (l *lineLog) find(prefix string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// wait returns the first line that starts with prefix. It fails the test when no such line appears within
// waitLimit.
func (l *lineLog) wait(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		if line, ok := l.find(prefix); ok {
			return line
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line starts with %q", prefix)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testWARP selects the device of the tests: WARP on Windows, which each Windows has, and the default device
// on macOS and on Linux, where the option WARP is an error. The default is the Metal device on macOS. On
// Linux it is the Vulkan device that the environment selects: the GPU of the host, or the software device
// of the Vulkan driver with GGFX_VIRGL_VULKAN=cpu.
const testWARP = runtime.GOOS == "windows"

// testServer is a running serve call on a loopback port. Each connection gets a device of testWARP.
type testServer struct {
	addr    string
	cancel  context.CancelFunc
	logs    *lineLog
	stopped chan struct{} // closed when serve returns
	err     error         // result of serve; read it only after stopped is closed
}

// startServer runs serve on a free loopback port. The cleanup cancels the server and waits for serve.
func startServer(t *testing.T) *testServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ts := &testServer{
		addr:    l.Addr().String(),
		cancel:  cancel,
		logs:    &lineLog{},
		stopped: make(chan struct{}),
	}
	go func() {
		ts.err = serve(ctx, l, openDecoder(testWARP), ts.logs.add)
		close(ts.stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-ts.stopped:
		case <-time.After(waitLimit):
			t.Error("serve did not return after the context ended")
		}
	})
	return ts
}

// TestRunDevice tests the start of the command with the device of the tests. The context has already ended,
// so the run returns at once after it prints the adapter line. A host without that device fails the test.
func TestRunDevice(t *testing.T) {
	args := []string{"-listen", "127.0.0.1:0"}
	if testWARP {
		args = append(args, "-warp")
	}
	var out, errb bytes.Buffer
	if code := run(canceledContext(), args, &out, &errb); code != 0 {
		t.Fatalf("exit code %d, want 0; stderr %q", code, errb.String())
	}
	verifyAdapterLine(t, out.String())
	if errb.Len() != 0 {
		t.Errorf("stderr %q, want none", errb.String())
	}
}

// TestServeReplay replays the clear and the triangle recordings, one connection after the other.
// Each TRANSFER_GET reply must equal the recorded pixel.
func TestServeReplay(t *testing.T) {
	ts := startServer(t)
	for _, c := range []struct {
		name      string
		tolerance int
	}{{"clear.stream", 1}, {"triangle.stream", 2}} {
		recs := readRecording(t, c.name)
		conn := dial(t, ts.addr)
		send(t, conn, clientBytes(recs))
		verifyReplies(t, conn, recs, c.tolerance)
		finish(t, conn)
	}
}

// TestServeTwoConnections runs the clear and the triangle recordings on two connections at the same time.
// The two connections send their requests in turns of writeChunk bytes.
func TestServeTwoConnections(t *testing.T) {
	ts := startServer(t)
	clr := readRecording(t, "clear.stream")
	tri := readRecording(t, "triangle.stream")
	a := dial(t, ts.addr)
	b := dial(t, ts.addr)
	sa, sb := clientBytes(clr), clientBytes(tri)
	early := len(sb) / 2 // bytes of the second connection that go out before the first one ends
	for len(sa) > 0 || early > 0 {
		if n := min(len(sa), writeChunk); n > 0 {
			send(t, a, sa[:n])
			sa = sa[n:]
		}
		if n := min(early, writeChunk); n > 0 {
			send(t, b, sb[:n])
			sb = sb[n:]
			early -= n
		}
	}
	verifyReplies(t, a, clr, 1)
	finish(t, a)
	// The second connection still has requests to send after the first one has ended.
	send(t, b, sb)
	verifyReplies(t, b, tri, 2)
	finish(t, b)
}

// TestServeLimit opens connections up to the limit. It verifies that the next connection is closed at once,
// and that a new connection is served after one of the open connections ends.
func TestServeLimit(t *testing.T) {
	ts := startServer(t)
	open := make([]*net.TCPConn, 0, maxConnections)
	for i := range maxConnections {
		c := dial(t, ts.addr)
		if err := getCaps(c); err != nil {
			t.Fatalf("connection %d of %d: %v", i+1, maxConnections, err)
		}
		open = append(open, c)
	}

	extra := dial(t, ts.addr)
	if err := extra.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	if _, err := extra.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("connection %d: read returned %v, want EOF at once", maxConnections+1, err)
	}
	ts.logs.wait(t, fmt.Sprintf("virgl-vtest: connection %d: refused", maxConnections+1))

	open[0].Close()
	deadline := time.Now().Add(waitLimit)
	for {
		c := dial(t, ts.addr)
		if err := getCaps(c); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no connection was served after one of the open connections ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServeBadClient sends a message with an unknown ID. The connection ends with a log line that names the
// error. The next connection is still served.
func TestServeBadClient(t *testing.T) {
	ts := startServer(t)
	bad := dial(t, ts.addr)
	send(t, bad, bytes.Repeat([]byte{0xff}, 16))
	line := ts.logs.wait(t, "virgl-vtest: connection 1: ")
	if !strings.Contains(line, "unknown ID") {
		t.Fatalf("log line %q does not name the unknown ID", line)
	}
	good := dial(t, ts.addr)
	if err := getCaps(good); err != nil {
		t.Fatalf("connection after the bad client: %v", err)
	}
}

// TestServeStop cancels the context while a connection is open. serve must return within 5 seconds, close
// the connection, and leave no goroutine running.
func TestServeStop(t *testing.T) {
	base := runtime.NumGoroutine()
	ts := startServer(t)
	conn := dial(t, ts.addr)
	if err := getCaps(conn); err != nil {
		t.Fatal(err)
	}

	ts.cancel()
	select {
	case <-ts.stopped:
	case <-time.After(waitLimit):
		t.Fatal("serve did not return within 5 seconds")
	}
	if ts.err != nil {
		t.Fatalf("serve: %v", ts.err)
	}
	if n, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("connection is open after serve returned: %d bytes, %v", n, err)
	}

	deadline := time.Now().Add(waitLimit)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines run after serve returned, want at most %d", runtime.NumGoroutine(), base)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
