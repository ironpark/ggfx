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

// Command comparepix compares the pixel lines of two output files of the decoder gate.
//
// Usage:
//
//	comparepix WANT GOT TOLERANCE
//	comparepix -const R,G,B,A GOT TOLERANCE
//
// A pixel line has the form "pixel X Y: R G B A". Other lines are ignored. Each pixel
// of WANT must exist in GOT, and no channel may differ by more than TOLERANCE. With
// -const, each pixel of GOT must equal the constant color within TOLERANCE.
//
// The exit status is 0 when the pixels match, 1 when they differ, and 2 for wrong
// arguments or files.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Exit statuses. A difference and a usage error differ, so a script can tell them apart.
const (
	exitMatch = 0
	exitDiff  = 1
	exitUsage = 2
)

const usage = `usage: comparepix WANT GOT TOLERANCE
       comparepix -const R,G,B,A GOT TOLERANCE
`

// pixel is one pixel line of an output file.
type pixel struct {
	x, y int
	rgba [4]int
}

// position is the key of a pixel.
type position struct{ x, y int }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run compares the pixels that args name and returns the exit status.
func run(args []string, stdout, stderr io.Writer) int {
	var (
		status int
		err    error
	)
	switch {
	case len(args) == 4 && args[0] == "-const":
		status, err = compareConst(args[1], args[2], args[3], stdout)
	case len(args) == 3:
		status, err = compareWant(args[0], args[1], args[2], stdout)
	default:
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	if err != nil {
		fmt.Fprintf(stderr, "comparepix: %v\n", err)
		return exitUsage
	}
	return status
}

// compareWant compares each pixel of the file wantPath with the pixel of the same position in gotPath.
func compareWant(wantPath, gotPath, tolText string, out io.Writer) (int, error) {
	tol, err := parseByte(tolText)
	if err != nil {
		return exitUsage, fmt.Errorf("tolerance: %w", err)
	}
	want, err := readPixels(wantPath)
	if err != nil {
		return exitUsage, err
	}
	if len(want) == 0 {
		return exitUsage, fmt.Errorf("%s holds no pixel line", wantPath)
	}
	got, err := readPixels(gotPath)
	if err != nil {
		return exitUsage, err
	}
	byPos := make(map[position][4]int, len(got))
	for _, p := range got {
		byPos[position{p.x, p.y}] = p.rgba
	}
	status := exitMatch
	for _, w := range want {
		g, ok := byPos[position{w.x, w.y}]
		if !ok {
			fmt.Fprintf(out, "pixel %d %d: missing in %s\n", w.x, w.y, gotPath)
			status = exitDiff
			continue
		}
		d := maxDiff(w.rgba, g)
		fmt.Fprintf(out, "pixel %d %d: want %s got %s %s\n", w.x, w.y, rgbaText(w.rgba), rgbaText(g), verdict(d, tol))
		if d > tol {
			status = exitDiff
		}
	}
	return status, nil
}

// compareConst compares each pixel of gotPath with the constant color colorText.
func compareConst(colorText, gotPath, tolText string, out io.Writer) (int, error) {
	tol, err := parseByte(tolText)
	if err != nil {
		return exitUsage, fmt.Errorf("tolerance: %w", err)
	}
	want, err := parseRGBA(colorText)
	if err != nil {
		return exitUsage, fmt.Errorf("color: %w", err)
	}
	got, err := readPixels(gotPath)
	if err != nil {
		return exitUsage, err
	}
	if len(got) == 0 {
		fmt.Fprintf(out, "%s holds no pixel line\n", gotPath)
		return exitDiff, nil
	}
	status := exitMatch
	for _, g := range got {
		d := maxDiff(g.rgba, want)
		fmt.Fprintf(out, "pixel %d %d: got %s want %s %s\n", g.x, g.y, rgbaText(g.rgba), rgbaText(want), verdict(d, tol))
		if d > tol {
			status = exitDiff
		}
	}
	return status, nil
}

// readPixels returns the pixel lines of the file at path in file order. A position that
// appears twice is an error.
func readPixels(path string) ([]pixel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var pixels []pixel
	seen := make(map[position]bool)
	for n, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "pixel" {
			continue
		}
		p, err := parsePixel(f)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, n+1, err)
		}
		at := position{p.x, p.y}
		if seen[at] {
			return nil, fmt.Errorf("%s line %d: pixel %d %d appears twice", path, n+1, p.x, p.y)
		}
		seen[at] = true
		pixels = append(pixels, p)
	}
	return pixels, nil
}

// parsePixel reads the fields of a pixel line. The fields are "pixel", X, "Y:", R, G, B, A.
func parsePixel(f []string) (pixel, error) {
	if len(f) != 7 || !strings.HasSuffix(f[2], ":") {
		return pixel{}, errors.New(`want "pixel X Y: R G B A"`)
	}
	x, errX := strconv.Atoi(f[1])
	y, errY := strconv.Atoi(strings.TrimSuffix(f[2], ":"))
	if errX != nil || errY != nil || x < 0 || y < 0 {
		return pixel{}, errors.New("the coordinates must be integers of 0 or more")
	}
	var rgba [4]int
	for i := range rgba {
		c, err := parseByte(f[3+i])
		if err != nil {
			return pixel{}, err
		}
		rgba[i] = c
	}
	return pixel{x: x, y: y, rgba: rgba}, nil
}

// parseRGBA reads a color of the form R,G,B,A with four values from 0 to 255.
func parseRGBA(s string) ([4]int, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return [4]int{}, fmt.Errorf("%q is not of the form R,G,B,A", s)
	}
	var rgba [4]int
	for i, part := range parts {
		c, err := parseByte(part)
		if err != nil {
			return [4]int{}, err
		}
		rgba[i] = c
	}
	return rgba, nil
}

// parseByte reads a decimal value from 0 to 255.
func parseByte(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 255 {
		return 0, fmt.Errorf("%q is not a value from 0 to 255", s)
	}
	return n, nil
}

// maxDiff returns the largest difference between two channels of a and b.
func maxDiff(a, b [4]int) int {
	m := 0
	for i := range a {
		d := a[i] - b[i]
		if d < 0 {
			d = -d
		}
		m = max(m, d)
	}
	return m
}

// verdict returns "ok" when the difference d is within tol, and "differs by d" otherwise.
func verdict(d, tol int) string {
	if d <= tol {
		return "ok"
	}
	return fmt.Sprintf("differs by %d", d)
}

// rgbaText returns the channels of c as "R G B A".
func rgbaText(c [4]int) string {
	return fmt.Sprintf("%d %d %d %d", c[0], c[1], c[2], c[3])
}
