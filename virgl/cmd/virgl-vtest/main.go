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

// Command virgl-vtest serves the virgl vtest protocol on Windows and macOS.
// Each connection draws on its own GPU device: Direct3D 11 on Windows, Metal
// on macOS. The flag -warp selects the software adapter of Windows. macOS has
// no software adapter, so the flag is an error there.
//
// Caution: the command sends guest shaders to the host GPU driver without
// confinement. Use it only with test programs. On macOS the system compiles
// the shaders in the service MTLCompilerService, which keeps a compiler crash
// out of the command. It limits neither the time nor the memory of a compile.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const defaultListen = "127.0.0.1:7200"

// maxLogText is the largest number of bytes of a message in one log line.
const maxLogText = 512

const usage = `Usage: virgl-vtest [-listen ADDR] [-warp]

virgl-vtest serves the virgl vtest protocol. Each connection draws on its own GPU device (Direct3D 11 on
Windows, Metal on macOS).
The command sends guest shaders to the host GPU driver without confinement. Use it only with test programs.

Flags:
  -listen ADDR  loopback address to listen on (default "127.0.0.1:7200")
  -warp         use the software adapter (WARP). Windows only: macOS has no software adapter.
  -h            print this text
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run parses args, validates the listen address, and runs the server until ctx ends. It returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("virgl-vtest", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", defaultListen, "loopback address to listen on")
	warp := fs.Bool("warp", false, "use the software adapter (Windows only)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		fmt.Fprintf(stderr, "virgl-vtest: %v\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "virgl-vtest: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if err := checkAddress(*listen); err != nil {
		fmt.Fprintf(stderr, "virgl-vtest: %v\n", err)
		return 2
	}
	return runServer(ctx, *listen, *warp, stdout, stderr)
}

// checkAddress returns an error unless addr names a loopback host and a valid port. The host must be a
// loopback IP address or localhost. The port is 0 to 65535, and 0 picks a free port.
func checkAddress(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("address %q needs a host and a port", addr)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("address %q: port must be 0 to 65535", addr)
	}
	if host == "localhost" {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return fmt.Errorf("address %q: host must be a loopback IP address or localhost", addr)
	}
	return nil
}

// logLine returns the log line of connection n with msg. It cuts msg to maxLogText bytes. It replaces each
// control character and each invalid UTF-8 byte with '?'.
func logLine(n int, msg string) string {
	if len(msg) > maxLogText {
		msg = msg[:maxLogText]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "virgl-vtest: connection %d: ", n)
	for msg != "" {
		r, size := utf8.DecodeRuneInString(msg)
		msg = msg[size:]
		if (r == utf8.RuneError && size == 1) || unicode.IsControl(r) {
			b.WriteByte('?')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
