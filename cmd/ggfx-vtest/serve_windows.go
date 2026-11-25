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
	"sync"

	"github.com/ironpark/ggfx/internal/gpu3d"
	"github.com/ironpark/ggfx/internal/graphicsdriver/directx"
	"github.com/ironpark/ggfx/virgl"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// maxConnections is the number of connections that run at the same time.
const maxConnections = 4

// openDevice returns a function that creates a Direct3D 11 device. WARP selects the software adapter.
func openDevice(warp bool) func() (gpu3d.Device, error) {
	return func() (gpu3d.Device, error) {
		d, err := directx.NewDevice3D(directx.Device3DOptions{WARP: warp})
		if err != nil {
			return nil, err
		}
		return d, nil
	}
}

// runServer opens a device to read the adapter name, listens on addr, and serves until ctx ends. It prints
// the adapter line to stdout and the errors to stderr. It returns the exit code.
func runServer(ctx context.Context, addr string, warp bool, stdout, stderr io.Writer) int {
	open := openDevice(warp)
	probe, err := open()
	if err != nil {
		fmt.Fprintf(stderr, "ggfx-vtest: device: %v\n", err)
		return 1
	}
	name := probe.AdapterName()
	probe.Close()

	l, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "ggfx-vtest: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "ggfx-vtest: %s on %s\n", name, l.Addr())
	logOut := func(line string) { fmt.Fprintln(stderr, line) }
	if err := serve(ctx, l, open, logOut); err != nil {
		fmt.Fprintf(stderr, "ggfx-vtest: %v\n", err)
		return 1
	}
	return 0
}

// serve accepts connections on l until ctx ends, and then it returns nil. Each connection runs on its own
// goroutine with its own device. At most maxConnections connections run at once. A further connection is
// closed at once. A connection error is logged and does not stop serve. An accept error stops serve and is
// returned. serve closes l and all open connections, and it waits for their goroutines before it returns.
func serve(ctx context.Context, l net.Listener, open func() (gpu3d.Device, error), log func(string)) error {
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
	open  func() (gpu3d.Device, error)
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

// serveDevice opens a device, serves conn with a decoder on it, and closes the device after the decoder.
func (s *server) serveDevice(conn net.Conn) error {
	dev, err := s.open()
	if err != nil {
		return fmt.Errorf("open device: %w", err)
	}
	err = vtest.Serve(conn, virgl.NewDecoder(dev))
	dev.Close()
	return err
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
