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

package virgl

import (
	"slices"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// oneBlock returns the layout of a format with blocks of one texel and the given bytes per block.
func oneBlock(stride, layer, bytes uint32) FormatLayout {
	return FormatLayout{Stride: stride, LayerStride: layer, BlockBytes: bytes, BlockWidth: 1, BlockHeight: 1}
}

// TestLayoutFormats verifies the layout of each format that the decoder accepts. Each byte count is
// written out by hand. The stride is the width times the bytes of a texel, and a layer is the stride
// times the height. A texel of R8 has one byte, R16G16B16A16_FLOAT has eight, and the others have
// four. A buffer counts one byte for each texel.
func TestLayoutFormats(t *testing.T) {
	cases := []struct {
		name                  string
		format, width, height uint32
		want                  FormatLayout
	}{
		{"R8G8B8A8 64x64", proto.FormatR8G8B8A8Unorm, 64, 64, oneBlock(256, 16384, 4)},
		{"B8G8R8A8 screen", proto.FormatB8G8R8A8Unorm, 720, 1280, oneBlock(2880, 3686400, 4)},
		{"B8G8R8X8 100x3", proto.FormatB8G8R8X8Unorm, 100, 3, oneBlock(400, 1200, 4)},
		{"R8G8B8X8 1x1", proto.FormatR8G8B8X8Unorm, 1, 1, oneBlock(4, 4, 4)},
		{"R8 texture 5x7", proto.FormatR8Unorm, 5, 7, oneBlock(5, 35, 1)},
		{"R8 texture 8192x8192", proto.FormatR8Unorm, 8192, 8192, oneBlock(8192, 67108864, 1)},
		{"R16G16B16A16_FLOAT 4x4", proto.FormatR16G16B16A16Float, 4, 4, oneBlock(32, 128, 8)},
		{"largest R16G16B16A16_FLOAT", proto.FormatR16G16B16A16Float, 8192, 4096, oneBlock(65536, 268435456, 8)},
		{"R8 buffer of 4096 bytes", proto.FormatR8Unorm, 4096, 1, oneBlock(4096, 4096, 1)},
		{"R8 buffer with height 0", proto.FormatR8Unorm, 4096, 0, oneBlock(4096, 4096, 1)},
		{"Z32_FLOAT 8x2", proto.FormatZ32Float, 8, 2, oneBlock(32, 64, 4)},
		{"Z24_UNORM_S8_UINT 33x17", proto.FormatZ24UnormS8Uint, 33, 17, oneBlock(132, 2244, 4)},
		{"S8_UINT_Z24_UNORM 3x3", proto.FormatS8UintZ24Unorm, 3, 3, oneBlock(12, 36, 4)},
		{"Z24X8_UNORM 10x10", proto.FormatZ24X8Unorm, 10, 10, oneBlock(40, 400, 4)},
		{"largest texture", proto.FormatR8G8B8A8Unorm, 8192, 8192, oneBlock(32768, 268435456, 4)},
		{"largest buffer", proto.FormatR8Unorm, 268435456, 1, oneBlock(268435456, 268435456, 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Layout(c.format, c.width, c.height)
			if err != nil {
				t.Fatalf("Layout(%d, %d, %d): %v", c.format, c.width, c.height, err)
			}
			if got != c.want {
				t.Fatalf("Layout(%d, %d, %d) = %+v, want %+v", c.format, c.width, c.height, got, c.want)
			}
		})
	}
}

// TestLayoutErrors verifies that Layout refuses each shape that CreateResource refuses: an unknown
// format, an empty size, and a size above the limit of the texture or the buffer.
func TestLayoutErrors(t *testing.T) {
	cases := []struct {
		name                  string
		format, width, height uint32
		want                  string
	}{
		{"format 0", 0, 4, 4, "format 0 is not supported for a 2D texture"},
		{"format 3", 3, 4, 4, "format 3 is not supported for a 2D texture"},
		{"Z16_UNORM", proto.FormatZ16Unorm, 4, 4, "format 16 is not supported for a 2D texture"},
		{"Z32_UNORM", proto.FormatZ32Unorm, 4, 4, "format 17 is not supported for a 2D texture"},
		{"R32_FLOAT", proto.FormatR32Float, 4, 4, "format 28 is not supported for a 2D texture"},
		{"format 65", 65, 4, 4, "format 65 is not supported for a 2D texture"},
		{"format 68", 68, 4, 4, "format 68 is not supported for a 2D texture"},
		{"format 135", 135, 4, 4, "format 135 is not supported for a 2D texture"},
		{"format 0xffffffff", 0xffffffff, 4, 4, "format 4294967295 is not supported for a 2D texture"},
		{"R16G16B16A16_FLOAT above 256 MiB", proto.FormatR16G16B16A16Float, 8192, 4097, "texture is 268500992 bytes, the limit is 268435456"},
		{"R16G16B16A16_FLOAT 8192x8192", proto.FormatR16G16B16A16Float, 8192, 8192, "texture is 536870912 bytes, the limit is 268435456"},
		{"texture width 0", proto.FormatR8G8B8A8Unorm, 0, 4, "texture width 0 is outside 1 to 8192"},
		{"texture height 0", proto.FormatR8G8B8A8Unorm, 4, 0, "texture height 0 is outside 1 to 8192"},
		{"texture width 8193", proto.FormatR8G8B8A8Unorm, 8193, 4, "texture width 8193 is outside 1 to 8192"},
		{"texture height 8193", proto.FormatZ32Float, 4, 8193, "texture height 8193 is outside 1 to 8192"},
		{"texture sides at 32 bits", proto.FormatR8G8B8A8Unorm, 0xffffffff, 0xffffffff, "texture width 4294967295 is outside"},
		{"buffer width 0", proto.FormatR8Unorm, 0, 1, "buffer width 0 is outside 1 to 268435456"},
		{"buffer above 256 MiB", proto.FormatR8Unorm, 268435457, 1, "buffer width 268435457 is outside 1 to 268435456"},
		{"buffer width at 32 bits", proto.FormatR8Unorm, 0xffffffff, 1, "buffer width 4294967295 is outside"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Layout(c.format, c.width, c.height)
			wantErr(t, err, c.want)
			if got != (FormatLayout{}) {
				t.Fatalf("Layout(%d, %d, %d) = %+v with an error, want the zero layout", c.format, c.width, c.height, got)
			}
		})
	}
}

// recordBytes returns the linear bytes of a resource of the table of dec.
func recordBytes(dec *Decoder, handle uint32) int64 {
	r := dec.fam.table.items[handle]
	return sizeOf(r.kind, r.args.Format, r.args.Width, r.args.Height)
}

// TestLayoutOfBufferHeight verifies that a buffer of height 0 and a buffer of height 1 have the same
// layout, as CreateResource accepts both.
func TestLayoutOfBufferHeight(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	want := oneBlock(16, 16, 1)
	for i, height := range []uint32{0, 1} {
		a := bufArgs(uint32(i+1), 16)
		a.Height = height
		got, err := LayoutOf(a)
		if err != nil || got != want {
			t.Fatalf("LayoutOf of a buffer with height %d = %+v, %v; want %+v", height, got, err, want)
		}
		mustCreateResource(t, dec, a)
		if size := recordBytes(dec, a.Handle); size != int64(got.LayerStride) {
			t.Fatalf("height %d: layer stride %d, resource size %d", height, got.LayerStride, size)
		}
	}
}

// TestLayoutOfRefusals verifies that LayoutOf runs the validation of CreateResource. Each shape that
// CreateResource refuses gives the same error from LayoutOf.
func TestLayoutOfRefusals(t *testing.T) {
	change := func(a vtest.ResourceArgs, f func(*vtest.ResourceArgs)) vtest.ResourceArgs {
		f(&a)
		return a
	}
	tex := texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4)
	buf := bufArgs(1, 16)
	cases := []struct {
		name string
		args vtest.ResourceArgs
	}{
		{"handle 0", texArgs(0, proto.FormatR8G8B8A8Unorm, 4, 4)},
		{"target", change(tex, func(a *vtest.ResourceArgs) { a.Target = 7 })},
		{"texture format", texArgs(1, 3, 4, 4)},
		{"R16G16B16A16_FLOAT above 256 MiB", texArgs(1, proto.FormatR16G16B16A16Float, 8192, 4097)},
		{"texture width 0", texArgs(1, proto.FormatR8G8B8A8Unorm, 0, 4)},
		{"texture width 8193", texArgs(1, proto.FormatR8G8B8A8Unorm, 8193, 4)},
		{"texture height 8193", texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 8193)},
		{"texture depth", change(tex, func(a *vtest.ResourceArgs) { a.Depth = 2 })},
		{"texture array size", change(tex, func(a *vtest.ResourceArgs) { a.ArraySize = 2 })},
		{"texture last level", change(tex, func(a *vtest.ResourceArgs) { a.LastLevel = 1 })},
		{"texture samples", change(tex, func(a *vtest.ResourceArgs) { a.Samples = 2 })},
		{"buffer format", change(buf, func(a *vtest.ResourceArgs) { a.Format = proto.FormatB8G8R8A8Unorm })},
		{"buffer width 0", bufArgs(1, 0)},
		{"buffer width above 256 MiB", bufArgs(1, 268435457)},
		{"buffer height 2", change(buf, func(a *vtest.ResourceArgs) { a.Height = 2 })},
		{"buffer depth", change(buf, func(a *vtest.ResourceArgs) { a.Depth = 2 })},
		{"buffer samples", change(buf, func(a *vtest.ResourceArgs) { a.Samples = 2 })},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, _ := newFakeDecoder(t)
			createErr := dec.CreateResource(c.args)
			if createErr == nil {
				t.Fatal("CreateResource accepts the shape, the case is not a refusal")
			}
			got, err := LayoutOf(c.args)
			if err == nil {
				t.Fatalf("LayoutOf accepts the shape that CreateResource refuses with %q: %+v", createErr, got)
			}
			if err.Error() != createErr.Error() {
				t.Fatalf("LayoutOf error %q, CreateResource error %q", err, createErr)
			}
			if got != (FormatLayout{}) {
				t.Fatalf("LayoutOf = %+v with an error, want the zero layout", got)
			}
		})
	}
}

// TestLayoutMatchesCreateResource verifies that Layout, LayoutOf, and CreateResource accept the same shapes.
// It also verifies that the layer stride equals the bytes that the resource table counts.
func TestLayoutMatchesCreateResource(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	formats := []uint32{0xffffffff, 1 << 31}
	for f := range uint32(300) {
		formats = append(formats, f)
	}
	var bufOK, texOK []uint32
	handle := uint32(0)
	for _, f := range formats {
		handle += 3
		buf := bufArgs(handle, 16)
		buf.Format = f
		tex := texArgs(handle+1, f, 4, 4)
		line := texArgs(handle+2, f, 16, 1)
		for _, c := range []struct {
			a     vtest.ResourceArgs
			ok    *[]uint32
			shape string
		}{{buf, &bufOK, "buffer"}, {tex, &texOK, "texture"}, {line, nil, "line"}} {
			createErr := dec.CreateResource(c.a)
			got, err := LayoutOf(c.a)
			if (err == nil) != (createErr == nil) {
				t.Fatalf("format %d, %s: LayoutOf error %v, CreateResource error %v", f, c.shape, err, createErr)
			}
			if createErr == nil {
				if c.ok != nil {
					*c.ok = append(*c.ok, f)
				}
				if size := recordBytes(dec, c.a.Handle); size != int64(got.LayerStride) {
					t.Errorf("format %d, %s: layer stride %d, resource size %d", f, c.shape, got.LayerStride, size)
				}
			}
		}
		// Layout reads R8 with a height of 0 or 1 as a buffer, and any other shape as a texture.
		layLine, errLine := Layout(f, 16, 1)
		wantLine, errWant := LayoutOf(line)
		if f == proto.FormatR8Unorm {
			wantLine, errWant = LayoutOf(buf)
		}
		if (errLine == nil) != (errWant == nil) || layLine != wantLine {
			t.Fatalf("format %d: Layout(16, 1) = %+v, %v; want %+v, %v", f, layLine, errLine, wantLine, errWant)
		}
		layTex, errTex := Layout(f, 4, 4)
		wantTex, errWant := LayoutOf(tex)
		if (errTex == nil) != (errWant == nil) || layTex != wantTex {
			t.Fatalf("format %d: Layout(4, 4) = %+v, %v; want %+v, %v", f, layTex, errTex, wantTex, errWant)
		}
	}
	if want := []uint32{64}; !slices.Equal(bufOK, want) {
		t.Fatalf("CreateResource accepts the buffer formats %v, want %v", bufOK, want)
	}
	if want := []uint32{1, 2, 18, 19, 20, 21, 64, 67, 94, 134}; !slices.Equal(texOK, want) {
		t.Fatalf("CreateResource accepts the texture formats %v, want %v", texOK, want)
	}
}
