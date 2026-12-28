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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// writeText writes text to the file name in dir and returns the path of the file.
func writeText(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// compareCase is one call of run. Each case with want and got compares two files. Each case with
// color compares the file got with a constant color.
type compareCase struct {
	name   string
	want   string // text of the WANT file, when color is empty
	got    string // text of the GOT file
	tol    string // the TOLERANCE argument
	color  string // the R,G,B,A argument of -const, when not empty
	status int    // the expected exit status
	text   string // text that the output holds, or empty
}

// TestRunCompare checks the exit status and the report of each comparison. The status is 0 for a
// match, 1 for a difference, and 2 for a usage error.
func TestRunCompare(t *testing.T) {
	const base = "GL_RENDERER: virgl (test)\npixel 2 2: 51 102 153 255\npixel 32 20: 90 95 70 255\nglError 0\n"
	cases := []compareCase{
		{name: "identical", want: base, got: base, tol: "0", status: exitMatch, text: "ok"},
		{name: "difference at the tolerance", want: "pixel 1 1: 10 10 10 10\n", got: "pixel 1 1: 12 10 10 10\n",
			tol: "2", status: exitMatch, text: "ok"},
		{name: "difference one above the tolerance", want: "pixel 1 1: 10 10 10 10\n", got: "pixel 1 1: 13 10 10 10\n",
			tol: "2", status: exitDiff, text: "differs by 3"},
		{name: "alpha only differs by one", want: "pixel 1 1: 10 10 10 10\n", got: "pixel 1 1: 10 10 10 11\n",
			tol: "0", status: exitDiff, text: "differs by 1"},
		{name: "tolerance 0 with equal pixels", want: "pixel 1 1: 7 7 7 7\n", got: "pixel 1 1: 7 7 7 7\n",
			tol: "0", status: exitMatch},
		{name: "tolerance 255 accepts any byte", want: "pixel 1 1: 0 0 0 0\n", got: "pixel 1 1: 255 255 255 255\n",
			tol: "255", status: exitMatch},
		{name: "missing pixel", want: "pixel 9 9: 1 2 3 4\n", got: "pixel 1 1: 1 2 3 4\n",
			tol: "2", status: exitDiff, text: "pixel 9 9: missing in"},
		{name: "pixel at the same place of another line", want: "pixel 1 1: 1 2 3 4\n", got: "pixel 2 1: 1 2 3 4\n",
			tol: "2", status: exitDiff, text: "pixel 1 1: missing in"},
		{name: "extra pixel of GOT is ignored", want: "pixel 1 1: 1 2 3 4\n",
			got: "pixel 1 1: 1 2 3 4\npixel 5 5: 9 9 9 9\n", tol: "0", status: exitMatch},
		{name: "one bad pixel of several", want: "pixel 1 1: 1 1 1 1\npixel 2 2: 1 1 1 1\n",
			got: "pixel 1 1: 1 1 1 1\npixel 2 2: 9 1 1 1\n", tol: "2", status: exitDiff, text: "differs by 8"},
		{name: "WANT without a pixel line", want: "GL_RENDERER: none\n", got: base, tol: "0",
			status: exitUsage, text: "holds no pixel line"},
		{name: "tolerance not a number", want: base, got: base, tol: "x", status: exitUsage, text: "tolerance"},
		{name: "tolerance 256", want: base, got: base, tol: "256", status: exitUsage, text: "from 0 to 255"},
		{name: "tolerance -1", want: base, got: base, tol: "-1", status: exitUsage, text: "from 0 to 255"},
		{name: "duplicate position", want: base, got: "pixel 1 1: 1 1 1 1\npixel 1 1: 1 1 1 1\n", tol: "0",
			status: exitUsage, text: "appears twice"},
		{name: "three channels", want: "pixel 1 1: 1 2 3\n", got: base, tol: "0",
			status: exitUsage, text: `want "pixel X Y: R G B A"`},
		{name: "negative coordinate", want: "pixel -1 2: 1 2 3 4\n", got: base, tol: "0",
			status: exitUsage, text: "coordinates must be integers"},
		{name: "channel 256", want: "pixel 1 1: 256 0 0 0\n", got: base, tol: "0",
			status: exitUsage, text: "from 0 to 255"},
		{name: "constant match", got: "pixel 1 1: 51 102 153 255\npixel 2 2: 51 102 153 255\n", tol: "1",
			color: "51,102,153,255", status: exitMatch, text: "ok"},
		{name: "constant at the tolerance", got: "pixel 1 1: 52 102 153 255\n", tol: "1",
			color: "51,102,153,255", status: exitMatch, text: "ok"},
		{name: "constant one above the tolerance", got: "pixel 1 1: 53 102 153 255\n", tol: "1",
			color: "51,102,153,255", status: exitDiff, text: "differs by 2"},
		{name: "constant with one bad pixel", got: "pixel 1 1: 51 102 153 255\npixel 2 2: 0 0 0 255\n", tol: "1",
			color: "51,102,153,255", status: exitDiff, text: "differs by 153"},
		{name: "constant without a pixel line", got: "GL_RENDERER: none\n", tol: "1",
			color: "51,102,153,255", status: exitDiff, text: "holds no pixel line"},
		{name: "constant with three values", got: base, tol: "1", color: "1,2,3",
			status: exitUsage, text: "is not of the form R,G,B,A"},
		{name: "constant value 256", got: base, tol: "1", color: "256,0,0,0",
			status: exitUsage, text: "from 0 to 255"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			got := writeText(t, dir, "got.txt", c.got)
			var args []string
			if c.color != "" {
				args = []string{"-const", c.color, got, c.tol}
			} else {
				want := writeText(t, dir, "want.txt", c.want)
				args = []string{want, got, c.tol}
			}
			var out, errOut bytes.Buffer
			status := run(args, &out, &errOut)
			if status != c.status {
				t.Fatalf("status %d, want %d; output %q; error %q", status, c.status, out.String(), errOut.String())
			}
			if c.text != "" && !strings.Contains(out.String()+errOut.String(), c.text) {
				t.Fatalf("output %q and error %q lack %q", out.String(), errOut.String(), c.text)
			}
		})
	}
}

// TestRunArguments checks the arguments that are not a comparison.
func TestRunArguments(t *testing.T) {
	dir := t.TempDir()
	got := writeText(t, dir, "got.txt", "pixel 1 1: 1 1 1 1\n")
	missing := filepath.Join(dir, "absent.txt")
	cases := []struct {
		name string
		args []string
		text string
	}{
		{"no arguments", nil, "usage: comparepix"},
		{"two arguments", []string{got, got}, "usage: comparepix"},
		{"four arguments without -const", []string{got, got, "0", "0"}, "usage: comparepix"},
		{"missing WANT file", []string{missing, got, "0"}, "absent.txt"},
		{"missing GOT file", []string{got, missing, "0"}, "absent.txt"},
		{"missing file in constant mode", []string{"-const", "1,1,1,1", missing, "0"}, "absent.txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if status := run(c.args, &out, &errOut); status != exitUsage {
				t.Fatalf("status %d, want %d", status, exitUsage)
			}
			if !strings.Contains(out.String()+errOut.String(), c.text) {
				t.Fatalf("output %q and error %q lack %q", out.String(), errOut.String(), c.text)
			}
		})
	}
}

// TestRunToleranceBorder checks each border of the tolerance: a difference equal to the tolerance
// matches, and a difference one above it does not.
func TestRunToleranceBorder(t *testing.T) {
	for tol := 0; tol <= 255; tol += 51 {
		for _, diff := range []int{tol, tol + 1} {
			if diff > 255 {
				continue
			}
			dir := t.TempDir()
			want := writeText(t, dir, "want.txt", "pixel 1 1: 0 0 0 0\n")
			got := writeText(t, dir, "got.txt", "pixel 1 1: 0 0 0 "+strconv.Itoa(diff)+"\n")
			var out, errOut bytes.Buffer
			status := run([]string{want, got, strconv.Itoa(tol)}, &out, &errOut)
			wantStatus := exitMatch
			if diff > tol {
				wantStatus = exitDiff
			}
			if status != wantStatus {
				t.Errorf("difference %d with tolerance %d: status %d, want %d", diff, tol, status, wantStatus)
			}
		}
	}
}
