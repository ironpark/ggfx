// Copyright 2026 The Ebitengine Authors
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

package graphics_test

import (
	"bytes"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
)

func TestExpandAlpha(t *testing.T) {
	for n := 0; n <= 65; n++ {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*37 + 13)
		}
		dst := make([]byte, 4*n)
		graphics.ExpandAlpha(dst, src)
		want := make([]byte, 4*n)
		for i, a := range src {
			want[4*i+0] = a
			want[4*i+1] = a
			want[4*i+2] = a
			want[4*i+3] = a
		}
		if !bytes.Equal(dst, want) {
			t.Fatalf("n=%d: got %v, want %v", n, dst, want)
		}
	}
}

func TestExtractChannel(t *testing.T) {
	for n := 0; n <= 65; n++ {
		src := make([]byte, 4*n)
		for i := range src {
			src[i] = byte(i*29 + 7)
		}
		for c := range 4 {
			dst := make([]byte, n)
			graphics.ExtractChannel(dst, src, c)
			want := make([]byte, n)
			for i := range want {
				want[i] = src[4*i+c]
			}
			if !bytes.Equal(dst, want) {
				t.Fatalf("n=%d channel=%d: got %v, want %v", n, c, dst, want)
			}
		}
	}
}

func TestAlphaConversionLengths(t *testing.T) {
	for name, f := range map[string]func(){
		"ExpandAlpha":           func() { graphics.ExpandAlpha(make([]byte, 3), make([]byte, 1)) },
		"ExtractChannel":        func() { graphics.ExtractChannel(make([]byte, 1), make([]byte, 3), 0) },
		"ExtractChannelNeg":     func() { graphics.ExtractChannel(make([]byte, 1), make([]byte, 4), -1) },
		"ExtractChannelTooHigh": func() { graphics.ExtractChannel(make([]byte, 1), make([]byte, 4), 4) },
		"ExtractChannelEmpty":   func() { graphics.ExtractChannel(nil, nil, 4) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			f()
		}()
	}
}
