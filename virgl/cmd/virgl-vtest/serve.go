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
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggfx/virgl"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// maxConnections is the number of connections that run at the same time.
const maxConnections = 4

// openFunc opens a GPU device (Direct3D 11 on Windows, Metal on macOS, Vulkan 1.3 on 64-bit Linux) with a
// decoder on it. It also returns the name of the adapter. The Close of the decoder closes the device.
type openFunc func() (*virgl.Decoder, string, error)

// openDecoder returns the function that opens the device. WARP selects the software adapter of Windows. On
// macOS and on Linux, where the option is not supported, the function then returns an error that wraps
// errors.ErrUnsupported. On Linux the variable GGFX_VIRGL_VULKAN=cpu of the environment selects the
// software device of the Vulkan driver.
func openDecoder(warp bool) openFunc {
	return func() (*virgl.Decoder, string, error) {
		return virgl.NewDeviceDecoder(virgl.DeviceOptions{WARP: warp})
	}
}

// maxRendererBytes matches the 63-byte NUL-terminated renderer field in virgl caps v2.
const maxRendererBytes = 63

// rendererName strips control characters and cuts adapter to at most maxRendererBytes at a UTF-8
// boundary, matching the GL_RENDERER string Mesa derives from caps v2.
func rendererName(adapter string) string {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, adapter)
	if len(name) > maxRendererBytes {
		cut := maxRendererBytes
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut]
	}
	return name
}

// adapterName opens a device, closes it, and returns the normalized renderer name of its adapter.
func adapterName(open openFunc) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, name, err := open()
	if err != nil {
		return "", err
	}
	dec.Close()
	return rendererName(name), nil
}

// runServer opens a device to read the adapter name, listens on addr, and serves until ctx ends. It prints
// the adapter line to stdout and the errors to stderr. It returns the exit code.
func runServer(ctx context.Context, addr string, warp bool, stdout, stderr io.Writer) int {
	open := openDecoder(warp)
	name, err := adapterName(open)
	if err != nil {
		fmt.Fprintf(stderr, "virgl-vtest: %v\n", err)
		return 1
	}

	l, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "virgl-vtest: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "virgl-vtest: %s on %s\n", name, l.Addr())
	logOut := func(line string) { fmt.Fprintln(stderr, line) }
	if err := serve(ctx, l, open, logOut); err != nil {
		fmt.Fprintf(stderr, "virgl-vtest: %v\n", err)
		return 1
	}
	return 0
}

// serve accepts connections on l until ctx ends, and then it returns nil. Each connection runs on its own
// goroutine with its own device. At most maxConnections connections run at once. A further connection is
// closed at once. A connection error is logged and does not stop serve. An accept error stops serve and is
// returned. serve closes l and all open connections, and it waits for their goroutines before it returns.
func serve(ctx context.Context, l net.Listener, open openFunc, log func(string)) error {
	s := &server{
		l:     l,
		open:  open,
		log:   log,
		slots: make(chan struct{}, maxConnections),
		conns: make(map[net.Conn]bool),
	}
	defer l.Close()
	stop := context.AfterFunc(ctx, s.shutdown)
	defer stop()

	var err error
	for n := 1; ; n++ {
		conn, aerr := l.Accept()
		if aerr != nil {
			if ctx.Err() == nil {
				err = fmt.Errorf("accept: %w", aerr)
			}
			break
		}
		s.accept(n, conn)
	}
	s.shutdown()
	s.wg.Wait()
	return err
}

// server holds the state that serve and its connection goroutines share.
type server struct {
	l     net.Listener
	open  openFunc
	log   func(string)
	slots chan struct{} // one token for each open connection
	wg    sync.WaitGroup

	logMu sync.Mutex // serializes the calls of log

	mu     sync.Mutex
	conns  map[net.Conn]bool // open connections
	closed bool              // true after shutdown
}

// accept starts a goroutine for connection n. It closes conn at once when the limit is reached or when the
// server has shut down.
func (s *server) accept(n int, conn net.Conn) {
	select {
	case s.slots <- struct{}{}:
	default:
		s.emit(logLine(n, fmt.Sprintf("refused, the limit of %d connections is reached", maxConnections)))
		conn.Close()
		return
	}
	if !s.track(conn) {
		conn.Close()
		<-s.slots
		return
	}
	s.wg.Add(1)
	go s.serveConn(n, conn)
}

// serveConn serves one connection on its own OS thread. It logs how the connection ended.
func (s *server) serveConn(n int, conn net.Conn) {
	defer s.wg.Done()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	err := s.serveDevice(conn)
	conn.Close()
	s.untrack(conn)
	<-s.slots
	switch {
	case err == nil:
		s.emit(logLine(n, "closed"))
	case !s.isClosed():
		s.emit(logLine(n, err.Error()))
	}
}

// serveDevice opens a device with a decoder on it and serves conn. Serve closes the decoder, and the decoder
// closes the device.
func (s *server) serveDevice(conn net.Conn) error {
	dec, _, err := s.open()
	if err != nil {
		return fmt.Errorf("open device: %w", err)
	}
	return vtest.Serve(conn, dec)
}

// emit passes one line to the log function. The calls are serialized.
func (s *server) emit(line string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.log(line)
}

// track records conn as open. It returns false when the server has shut down.
func (s *server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[conn] = true
	return true
}

// untrack removes conn from the open connections.
func (s *server) untrack(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
}

// isClosed reports whether shutdown has started.
func (s *server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// shutdown closes the listener and every open connection, and it refuses later connections. It is safe to
// call more than once.
func (s *server) shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.l.Close()
	for conn := range s.conns {
		conn.Close()
	}
}
