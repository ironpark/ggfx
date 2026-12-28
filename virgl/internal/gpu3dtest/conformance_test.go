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

package gpu3dtest

import (
	"bytes"
	"image"
	"reflect"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestShaderSets verifies that the suite has each shader in each shader language, with the entry point of
// its stage, and that a language without shaders gives an error.
func TestShaderSets(t *testing.T) {
	for _, lang := range []gpu3d.ShaderLanguage{gpu3d.ShaderHLSL, gpu3d.ShaderMSL} {
		set, err := shadersFor(lang)
		if err != nil {
			t.Fatalf("language %d: %v", lang, err)
		}
		v := reflect.ValueOf(set)
		for i := range v.NumField() {
			name, text := v.Type().Field(i).Name, v.Field(i).String()
			entry := fragmentEntry
			if strings.HasSuffix(name, "VS") {
				entry = vertexEntry
			}
			if !strings.Contains(text, entry+"(") {
				t.Errorf("language %d: the shader %s has no entry point %s", lang, name, entry)
			}
			if len(text) > gpu3d.MaxShaderBytes {
				t.Errorf("language %d: the shader %s has %d bytes, the limit is %d", lang, name, len(text), gpu3d.MaxShaderBytes)
			}
		}
	}
	if _, err := shadersFor(gpu3d.ShaderMSL + 1); err == nil {
		t.Error("a language without shaders gave no error")
	}
}

// TestStored verifies the bytes that the suite expects from a read of each format.
func TestStored(t *testing.T) {
	c := [4]byte{1, 2, 3, 4}
	for _, tc := range []struct {
		format gpu3d.Format
		want   []byte
	}{
		{gpu3d.FormatRGBA8, []byte{1, 2, 3, 4}},
		{gpu3d.FormatBGRA8, []byte{3, 2, 1, 4}},
		{gpu3d.FormatRGBX8, []byte{1, 2, 3, 255}},
		{gpu3d.FormatBGRX8, []byte{3, 2, 1, 255}},
		{gpu3d.FormatR8, []byte{1}},
	} {
		if got := stored(tc.format, c); !bytes.Equal(got, tc.want) || len(got) != tc.format.Size() {
			t.Errorf("stored(%d) = %v, want %v", tc.format, got, tc.want)
		}
	}
}

// TestCopied verifies the image that the suite expects after a copy with and without a flip.
func TestCopied(t *testing.T) {
	c := gpu3d.TextureCopy{SrcRect: image.Rect(10, 20, 14, 23), DstOrigin: image.Pt(2, 3)}
	plain := copied(gpu3d.FormatRGBA8, c)
	if got, want := plain(2, 3), copySource(10, 20); got != want {
		t.Errorf("first texel of the copy = %v, want %v", got, want)
	}
	if got, want := plain(5, 5), copySource(13, 22); got != want {
		t.Errorf("last texel of the copy = %v, want %v", got, want)
	}
	if got := plain(6, 5); got != copyFill {
		t.Errorf("texel outside the copy = %v, want %v", got, copyFill)
	}
	c.FlipY = true
	flipped := copied(gpu3d.FormatBGRX8, c)
	s := copySource(10, 22)
	if got, want := flipped(2, 3), [4]byte{s[2], s[1], s[0], 255}; got != want {
		t.Errorf("first texel of the flipped copy = %v, want %v", got, want)
	}
}

// TestQuadList verifies that the triangles of a quad are counterclockwise in clip space.
func TestQuadList(t *testing.T) {
	q := quadList(-1, -1, 1, 1, [3]float32{})
	if len(q) != 6 || len(vertexBytes(q)) != 6*vertexStride {
		t.Fatalf("%d vertices and %d bytes, want 6 and %d", len(q), len(vertexBytes(q)), 6*vertexStride)
	}
	for i := 0; i < len(q); i += 3 {
		a, b, c := q[i], q[i+1], q[i+2]
		if area := (b[0]-a[0])*(c[1]-a[1]) - (c[0]-a[0])*(b[1]-a[1]); area <= 0 {
			t.Errorf("triangle %d has the area %g, want a counterclockwise triangle", i/3, area)
		}
	}
}
