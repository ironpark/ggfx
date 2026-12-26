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

package d3d11

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// errorPrefix starts each error that the device and its resources return.
const errorPrefix = "d3d11: "

// openResourceDevice creates a device with opts and closes it at the end of the test. The test skips on
// a host without a hardware device. Each Windows has WARP, so a host without it fails the test.
func openResourceDevice(t *testing.T, opts Device3DOptions) *Device3D {
	t.Helper()

	d, err := NewDevice3D(opts)
	if err != nil {
		if opts.WARP {
			t.Fatalf("WARP device: %v", err)
		}
		t.Skipf("hardware device is not available: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// resourceDeviceOptions lists the devices that the resource tests run on. The subtests are named
// after the first field.
var resourceDeviceOptions = []struct {
	name string
	opts Device3DOptions
}{
	{"warp", Device3DOptions{WARP: true}},
	{"hardware", Device3DOptions{}},
}

// forEachResourceOptions runs fn in one subtest for each device of resourceDeviceOptions.
func forEachResourceOptions(t *testing.T, fn func(t *testing.T, opts Device3DOptions)) {
	t.Helper()

	for _, c := range resourceDeviceOptions {
		t.Run(c.name, func(t *testing.T) {
			fn(t, c.opts)
		})
	}
}

// forEachResourceDevice runs fn in one subtest for each device of resourceDeviceOptions. Each
// subtest has its own device.
func forEachResourceDevice(t *testing.T, fn func(t *testing.T, d *Device3D, opts Device3DOptions)) {
	t.Helper()

	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		fn(t, openResourceDevice(t, opts), opts)
	})
}

// mustBuffer creates a buffer with NewBuffer and closes it at the end of the test.
func mustBuffer(t *testing.T, d *Device3D, desc gpu3d.BufferDesc) *buffer3D {
	t.Helper()

	gb, err := d.NewBuffer(desc)
	if err != nil {
		t.Fatalf("NewBuffer(%+v): %v", desc, err)
	}
	b, ok := gb.(*buffer3D)
	if !ok {
		t.Fatalf("NewBuffer returned %T, want *buffer3D", gb)
	}
	t.Cleanup(b.Close)
	return b
}

// mustTexture creates a texture with NewTexture and closes it at the end of the test.
func mustTexture(t *testing.T, d *Device3D, desc gpu3d.TextureDesc) *texture3D {
	t.Helper()

	gt, err := d.NewTexture(desc)
	if err != nil {
		t.Fatalf("NewTexture(%+v): %v", desc, err)
	}
	tex, ok := gt.(*texture3D)
	if !ok {
		t.Fatalf("NewTexture returned %T, want *texture3D", gt)
	}
	t.Cleanup(tex.Close)
	return tex
}

// bufferBytes copies the content of b to a staging buffer and returns it.
func bufferBytes(t *testing.T, d *Device3D, b *buffer3D) []byte {
	t.Helper()

	staging, err := d.device.CreateBuffer(&_D3D11_BUFFER_DESC{
		ByteWidth:      uint32(b.desc.Size),
		Usage:          _D3D11_USAGE_STAGING,
		CPUAccessFlags: uint32(_D3D11_CPU_ACCESS_READ),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Release()

	d.context.CopyResource(unsafe.Pointer(staging), unsafe.Pointer(b.buf))
	var mapped _D3D11_MAPPED_SUBRESOURCE
	if err := d.context.Map(unsafe.Pointer(staging), 0, _D3D11_MAP_READ, 0, &mapped); err != nil {
		t.Fatal(err)
	}
	defer d.context.Unmap(unsafe.Pointer(staging), 0)

	out := make([]byte, b.desc.Size)
	copy(out, unsafe.Slice((*byte)(mapped.pData), b.desc.Size))
	return out
}

// readTexture returns the rectangle r of tex with rows of stride bytes. It fails the test on an
// error.
func readTexture(t *testing.T, tex *texture3D, r image.Rectangle, stride int) []byte {
	t.Helper()

	got, err := tex.Read(r, stride)
	if err != nil {
		t.Fatalf("Read(%v, %d): %v", r, stride, err)
	}
	return got
}

// requireD3D11Error fails the test when err is nil or when its text does not start with errorPrefix.
func requireD3D11Error(t *testing.T, what string, err error) {
	t.Helper()

	if err == nil {
		t.Errorf("%s: got nil error, want an error", what)
		return
	}
	if !strings.HasPrefix(err.Error(), errorPrefix) {
		t.Errorf("%s: error %q does not start with %q", what, err, errorPrefix)
	}
}

// requireRemovedError fails the test when err does not report a removed device.
func requireRemovedError(t *testing.T, what string, err error) {
	t.Helper()

	requireD3D11Error(t, what, err)
	if err != nil && !strings.Contains(err.Error(), "the device is removed") {
		t.Errorf("%s: error %q does not report a removed device", what, err)
	}
}

// requireValidationError fails the test when err is not the descriptor error of want.
func requireValidationError(t *testing.T, err, want error) {
	t.Helper()

	if want == nil {
		t.Fatal("the test descriptor is valid, want an invalid one")
	}
	if err == nil || err.Error() != want.Error() {
		t.Fatalf("error = %v, want %v", err, want)
	}
	if !strings.HasPrefix(err.Error(), "gpu3d: ") {
		t.Errorf("error %q does not start with %q", err, "gpu3d: ")
	}
}

// requireSameBytes fails the test when got and want differ. It names the first differing byte.
func requireSameBytes(t *testing.T, what string, got, want []byte) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("%s: got %d bytes, want %d", what, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: byte %d is %d, want %d", what, i, got[i], want[i])
		}
	}
}

// pixelError returns an error when got does not hold texels texels that match want. Each texel
// has four bytes. The first three bytes may differ by tolerance. The alpha byte must match
// exactly.
func pixelError(got []byte, texels int, want [4]byte, tolerance int) error {
	if len(got) != 4*texels {
		return fmt.Errorf("got %d bytes, want %d for %d texels", len(got), 4*texels, texels)
	}
	for i := 0; i+4 <= len(got); i += 4 {
		for c := 0; c < 4; c++ {
			limit := tolerance
			if c == 3 {
				limit = 0
			}
			diff := int(got[i+c]) - int(want[c])
			if diff < -limit || diff > limit {
				return fmt.Errorf("texel %d byte %d is %d, want %d with tolerance %d", i/4, c, got[i+c], want[c], limit)
			}
		}
	}
	return nil
}

// requirePixels fails the test when got does not hold texels texels that match want. See
// pixelError for the rules.
func requirePixels(t *testing.T, what string, got []byte, texels int, want [4]byte, tolerance int) {
	t.Helper()

	if err := pixelError(got, texels, want, tolerance); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// patternBytes returns n bytes with a value that depends on the index.
func patternBytes(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + 3)
	}
	return p
}

// applyRect copies the rectangle r of src into pixels. The pixels are a texture that is width
// texels wide. The rows of src are srcStride bytes apart.
func applyRect(pixels []byte, width int, r image.Rectangle, src []byte, srcStride int) {
	rowBytes := 4 * r.Dx()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		from := (y - r.Min.Y) * srcStride
		to := (y*width + r.Min.X) * 4
		copy(pixels[to:to+rowBytes], src[from:from+rowBytes])
	}
}

// expandRows returns rows of pixels that are stride bytes apart. The padding is 0.
func expandRows(pixels []byte, rowBytes, rows, stride int) []byte {
	out := make([]byte, stride*rows)
	for y := 0; y < rows; y++ {
		copy(out[y*stride:], pixels[y*rowBytes:(y+1)*rowBytes])
	}
	return out
}

// controlReleaseCounts returns the reference counts that remain after a device without
// resources is closed. These counts are the baseline of the reference test. The control uses the
// driver type of opts.
func controlReleaseCounts(t *testing.T, opts Device3DOptions) (device uint32, adapter uint32) {
	t.Helper()

	driver := _D3D_DRIVER_TYPE_HARDWARE
	if opts.WARP {
		driver = _D3D_DRIVER_TYPE_WARP
	}
	cd, _, cc, err := _D3D11CreateDevice(nil, driver, 0, 0, []_D3D_FEATURE_LEVEL{_D3D_FEATURE_LEVEL_11_0}, true, true)
	if err != nil {
		if opts.WARP {
			t.Fatalf("control WARP device: %v", err)
		}
		t.Skipf("control hardware device is not available: %v", err)
	}
	control := (*_ID3D11Device)(cd)
	controlCtx := (*_ID3D11DeviceContext)(cc)
	return releaseCounts(t, control, func() {
		controlCtx.ClearState()
		controlCtx.Flush()
		controlCtx.Release()
		control.Release()
	})
}

func TestDevice3DResourceBuffer(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, size := range []int{1, 3, 60, 65536} {
			t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
				b := mustBuffer(t, d, gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex})
				want := make([]byte, size)
				requireSameBytes(t, "new buffer", bufferBytes(t, d, b), want)

				// Update the whole buffer from offset 0.
				full := patternBytes(size)
				if err := b.Update(0, full); err != nil {
					t.Fatal(err)
				}
				copy(want, full)
				requireSameBytes(t, "after the update at 0", bufferBytes(t, d, b), want)

				// Update one byte in the middle.
				mid := size / 2
				if err := b.Update(mid, []byte{0xEE}); err != nil {
					t.Fatal(err)
				}
				want[mid] = 0xEE
				requireSameBytes(t, "after the update in the middle", bufferBytes(t, d, b), want)

				// Update the last byte.
				end := size - 1
				if err := b.Update(end, []byte{0xDD}); err != nil {
					t.Fatal(err)
				}
				want[end] = 0xDD
				requireSameBytes(t, "after the update at the end", bufferBytes(t, d, b), want)

				// Each write below is outside the buffer. It fails and changes nothing.
				for _, c := range []struct {
					name string
					off  int
					n    int
				}{
					{"offset -1", -1, 1},
					{"negative offset with the whole buffer", -1, size},
					{"one byte past the end", size, 1},
					{"two bytes from the last byte", size - 1, 2},
					{"whole buffer plus one byte", 0, size + 1},
					{"offset MaxInt", math.MaxInt, 1},
					{"offset MaxInt without data", math.MaxInt, 0},
				} {
					requireD3D11Error(t, c.name, b.Update(c.off, bytes.Repeat([]byte{0xAB}, c.n)))
				}
				requireSameBytes(t, "after the failed updates", bufferBytes(t, d, b), want)

				// Empty data at the start and at the end returns nil and changes nothing.
				for _, off := range []int{0, size} {
					if err := b.Update(off, nil); err != nil {
						t.Errorf("Update(%d, nil): %v", off, err)
					}
					if err := b.Update(off, []byte{}); err != nil {
						t.Errorf("Update(%d, empty): %v", off, err)
					}
				}
				requireSameBytes(t, "after the empty updates", bufferBytes(t, d, b), want)
			})
		}
	})
}

func TestDevice3DResourceBufferUsage(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		_, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageConstant})
		requireD3D11Error(t, "UsageConstant", err)
		_, err = d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex | gpu3d.UsageConstant})
		requireD3D11Error(t, "UsageVertex with UsageConstant", err)

		b := mustBuffer(t, d, gpu3d.BufferDesc{Size: 60, Usage: gpu3d.UsageVertex | gpu3d.UsageIndex})
		requireSameBytes(t, "new vertex and index buffer", bufferBytes(t, d, b), make([]byte, 60))
		p := patternBytes(60)
		if err := b.Update(0, p); err != nil {
			t.Fatal(err)
		}
		requireSameBytes(t, "vertex and index buffer after the update", bufferBytes(t, d, b), p)
	})
}

func TestDevice3DResourceBindFlags(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, opts Device3DOptions) {
		vb := mustBuffer(t, d, gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex})
		ib := mustBuffer(t, d, gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageIndex})
		d.context.IASetVertexBuffers(0, []*_ID3D11Buffer{vb.buf}, []uint32{16}, []uint32{0})
		d.context.IASetIndexBuffer(ib.buf, _DXGI_FORMAT_R32_UINT, 0)
		if err := d.device.GetDeviceRemovedReason(); err != nil {
			t.Fatalf("the device is removed after the bind calls: %v", err)
		}

		// Probe the missing bind flag on WARP only. A bad call on the hardware driver could
		// disturb the display. The call has no result, so the removed reason is the only result.
		if !opts.WARP {
			return
		}
		d.context.IASetIndexBuffer(vb.buf, _DXGI_FORMAT_R32_UINT, 0)
		t.Logf("vertex-only buffer bound as the index buffer: removed reason %v", d.device.GetDeviceRemovedReason())
	})
}

func TestDevice3DResourceTextureUpdateRead(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		const width, height = 8, 5

		for _, usage := range []gpu3d.Usage{gpu3d.UsageSampled, gpu3d.UsageRenderTarget} {
			t.Run(fmt.Sprintf("usage %#x", usage), func(t *testing.T) {
				tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: usage})
				model := make([]byte, width*height*4)

				// The source rows are 100 bytes apart. The bytes between the pixels are 0xEE.
				const srcStride = 100
				r := image.Rect(2, 1, 5, 4)
				src := bytes.Repeat([]byte{0xEE}, srcStride*3)
				for y := 0; y < r.Dy(); y++ {
					for x := 0; x < r.Dx(); x++ {
						for c := 0; c < 4; c++ {
							src[y*srcStride+4*x+c] = byte(1 + 4*(y*r.Dx()+x) + c)
						}
					}
				}
				if err := tex.Update(r, src, srcStride); err != nil {
					t.Fatal(err)
				}
				applyRect(model, width, r, src, srcStride)

				// Read the whole texture with rows of 1024 bytes. The padding is 0.
				got := readTexture(t, tex, image.Rect(0, 0, width, height), 1024)
				requireSameBytes(t, "whole texture with stride 1024", got, expandRows(model, 4*width, height, 1024))

				// The corners of tex are zero, so a read from the wrong place still matches. Read the
				// corners and a 3 x 2 rectangle of a second texture that holds a pattern.
				filled := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: usage})
				pattern := patternBytes(width * height * 4)
				if err := filled.Update(image.Rect(0, 0, width, height), pattern, 4*width); err != nil {
					t.Fatal(err)
				}

				// Read each corner texel.
				for _, c := range []image.Point{{0, 0}, {width - 1, 0}, {0, height - 1}, {width - 1, height - 1}} {
					got := readTexture(t, filled, image.Rectangle{Min: c, Max: c.Add(image.Pt(1, 1))}, 4)
					i := (c.Y*width + c.X) * 4
					requireSameBytes(t, fmt.Sprintf("corner %v", c), got, pattern[i:i+4])
				}

				// Read a 3 x 2 rectangle with rows of 12 bytes.
				r2 := image.Rect(2, 1, 5, 3)
				var want []byte
				for y := r2.Min.Y; y < r2.Max.Y; y++ {
					i := (y*width + r2.Min.X) * 4
					want = append(want, pattern[i:i+12]...)
				}
				requireSameBytes(t, "3 x 2 rectangle with stride 12", readTexture(t, filled, r2, 12), want)
			})
		}
	})
}

func TestDevice3DResourceTextureErrors(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		const width, height = 8, 5
		full := image.Rect(0, 0, width, height)
		tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})

		// Fill the texture with a known pattern. The rows are 32 bytes apart.
		model := patternBytes(width * height * 4)
		if err := tex.Update(full, model, 4*width); err != nil {
			t.Fatal(err)
		}

		// Each update below is invalid. The data is long enough, so only the rectangle or the stride
		// can cause the error.
		long := bytes.Repeat([]byte{0xAB}, 4096)
		for _, c := range []struct {
			name   string
			r      image.Rectangle
			p      []byte
			stride int
		}{
			{"left by one", image.Rect(-1, 0, 2, 2), long, 32},
			{"negative min y", image.Rect(0, -1, 2, 2), long, 32},
			{"right by one", image.Rect(0, 0, 9, 1), long, 36},
			{"bottom by one", image.Rect(0, 0, 1, 6), long, 32},
			{"stride one byte short", full, long, 4*width - 1},
			{"stride above 1<<24", image.Rect(0, 0, 8, 1), long, 1<<24 + 1},
			{"data one byte short", full, long[:4*width*4+4*width-1], 4 * width},                     // needs 160 bytes
			{"data one byte short with stride 100", image.Rect(2, 1, 5, 4), long[:100*2+4*3-1], 100}, // needs 212 bytes
		} {
			requireD3D11Error(t, c.name, tex.Update(c.r, c.p, c.stride))
		}
		requireSameBytes(t, "after the failed updates", readTexture(t, tex, full, 4*width), model)

		// Data of exactly stride*(h-1)+w*4 bytes is accepted.
		r := image.Rect(2, 1, 5, 4)
		exact := patternBytes(100*2 + 4*3)
		if err := tex.Update(r, exact, 100); err != nil {
			t.Fatalf("exact data length: %v", err)
		}
		applyRect(model, width, r, exact, 100)
		requireSameBytes(t, "after the exact-length update", readTexture(t, tex, full, 4*width), model)

		for _, c := range []struct {
			name   string
			r      image.Rectangle
			stride int
		}{
			{"read right by one", image.Rect(0, 0, 9, 5), 36},
			{"read negative min x", image.Rect(-1, 0, 2, 2), 8},
			{"read stride one byte short", full, 4*width - 1},
		} {
			_, err := tex.Read(c.r, c.stride)
			requireD3D11Error(t, c.name, err)
		}

		// A 1 x 8192 texture with rows of 40000 bytes needs 327,680,000 bytes. That is above 64 MiB.
		column := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		_, err := column.Read(image.Rect(0, 0, 1, 8192), 40000)
		requireD3D11Error(t, "read above 64 MiB", err)
	})
}

func TestDevice3DResourceStrideLimits(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		// One texel needs 4 bytes, so a row of exactly 1<<24 bytes is accepted.
		one := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		if err := one.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 1<<24); err != nil {
			t.Fatalf("stride 1<<24: %v", err)
		}
		requireSameBytes(t, "1 x 1 texel with stride 1<<24", readTexture(t, one, image.Rect(0, 0, 1, 1), 4), []byte{1, 2, 3, 4})
		requireD3D11Error(t, "stride 1<<24 plus one", one.Update(image.Rect(0, 0, 1, 1), []byte{5, 6, 7, 8}, 1<<24+1))

		// The rows of 1 x 8192 with a stride of 1<<20 need more than 8 GB. Data of 64 bytes is too short,
		// and the call returns an error without a panic.
		column := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		requireD3D11Error(t, "1 x 8192 with stride 1<<20 and 64 bytes", column.Update(image.Rect(0, 0, 1, 8192), make([]byte, 64), 1<<20))
	})
}

func TestDevice3DResourceReadLimit(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		// A 1 x 64 read with a stride of 1<<20 reads exactly 64 MiB.
		column := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 64, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		got, err := column.Read(image.Rect(0, 0, 1, 64), 1<<20)
		if err != nil {
			t.Fatalf("read of 64 MiB: %v", err)
		}
		if len(got) != 64<<20 {
			t.Fatalf("read of 64 MiB returned %d bytes, want %d", len(got), 64<<20)
		}

		// One byte more of stride is above the limit.
		_, err = column.Read(image.Rect(0, 0, 1, 64), 1<<20+1)
		requireD3D11Error(t, "stride one byte above 64 MiB", err)

		// A 1 x 1 read with a stride of 64 MiB plus one is above the limit.
		one := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		_, err = one.Read(image.Rect(0, 0, 1, 1), 64<<20+1)
		requireD3D11Error(t, "1 x 1 read with a stride of 64 MiB plus one", err)

		// math.MaxInt is the largest int. It must not overflow the size limit.
		tall := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 2, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
		_, err = tall.Read(image.Rect(0, 0, 1, 2), math.MaxInt)
		requireD3D11Error(t, "stride math.MaxInt with two rows", err)
	})
}

func TestDevice3DResourceEmptyRectangles(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		const width, height = 4, 4
		full := image.Rect(0, 0, width, height)
		tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled | gpu3d.UsageRenderTarget})
		p := patternBytes(width * height * 4)
		if err := tex.Update(full, p, 4*width); err != nil {
			t.Fatal(err)
		}

		// The zero rectangle and a rectangle with Min above Max are both empty.
		for _, r := range []image.Rectangle{{}, {Min: image.Pt(3, 3), Max: image.Pt(1, 1)}} {
			if err := tex.Update(r, nil, 0); err != nil {
				t.Errorf("Update(%v, nil, 0): %v", r, err)
			}
			got, err := tex.Read(r, 0)
			if err != nil {
				t.Errorf("Read(%v, 0): %v", r, err)
			}
			if got == nil {
				t.Errorf("Read(%v, 0) returned nil, want an empty slice", r)
			} else if len(got) != 0 {
				t.Errorf("Read(%v, 0) returned %d bytes, want 0", r, len(got))
			}
		}
		requireSameBytes(t, "after the empty rectangles", readTexture(t, tex, full, 4*width), p)
	})
}

func TestDevice3DResourceXPadding(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		for _, c := range []struct {
			name   string
			format gpu3d.Format
			want   [4]byte
		}{
			{"RGBX8", gpu3d.FormatRGBX8, [4]byte{51, 102, 153, 255}},
			{"BGRX8", gpu3d.FormatBGRX8, [4]byte{153, 102, 51, 255}},
		} {
			t.Run(c.name, func(t *testing.T) {
				tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 4, Height: 4, Format: c.format, Usage: gpu3d.UsageRenderTarget})

				// Clear with alpha 0. Read sets the alpha byte of each pixel to 255.
				if err := tex.Clear([4]float32{0.2, 0.4, 0.6, 0}); err != nil {
					t.Fatal(err)
				}
				const stride = 64
				got := readTexture(t, tex, image.Rect(0, 0, 2, 3), stride)
				if len(got) != stride*3 {
					t.Fatalf("Read returned %d bytes, want %d", len(got), stride*3)
				}
				for y := 0; y < 3; y++ {
					row := got[y*stride : (y+1)*stride]
					requirePixels(t, fmt.Sprintf("row %d", y), row[:8], 2, c.want, 1)
					requireSameBytes(t, fmt.Sprintf("row %d padding", y), row[8:], make([]byte, stride-8))
				}
			})
		}
	})
}

func TestDevice3DResourcePixelError(t *testing.T) {
	var zero [4]byte
	if err := pixelError(make([]byte, 12), 3, zero, 0); err != nil {
		t.Errorf("three zero texels: %v", err)
	}
	if err := pixelError(make([]byte, 8), 3, zero, 0); err == nil {
		t.Error("two bytes of three texels: got nil, want an error")
	}
	if err := pixelError(make([]byte, 16), 3, zero, 0); err == nil {
		t.Error("four texels for three: got nil, want an error")
	}
	got := make([]byte, 8)
	got[4] = 9
	if err := pixelError(got, 2, zero, 0); err == nil {
		t.Error("byte 4 is 9 with tolerance 0: got nil, want an error")
	}
	got[4] = 1
	if err := pixelError(got, 2, zero, 1); err != nil {
		t.Errorf("byte 4 is 1 with tolerance 1: %v", err)
	}
	got[4], got[7] = 0, 1
	if err := pixelError(got, 2, zero, 1); err == nil {
		t.Error("alpha byte is 1 with tolerance 1: got nil, want an error")
	}
}

func TestDevice3DResourceClear(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		const width, height = 8, 5
		full := image.Rect(0, 0, width, height)

		for _, c := range []struct {
			name   string
			format gpu3d.Format
			alpha  float32
			want   [4]byte
		}{
			{"RGBA8", gpu3d.FormatRGBA8, 1, [4]byte{51, 102, 153, 255}},
			{"BGRA8", gpu3d.FormatBGRA8, 1, [4]byte{153, 102, 51, 255}},
			{"RGBX8", gpu3d.FormatRGBX8, 0, [4]byte{51, 102, 153, 255}},
			{"BGRX8", gpu3d.FormatBGRX8, 0, [4]byte{153, 102, 51, 255}},
		} {
			t.Run(c.name, func(t *testing.T) {
				tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: c.format, Usage: gpu3d.UsageRenderTarget})

				// Fill the texture first, so the test sees the clear and not the old content.
				if err := tex.Update(full, bytes.Repeat([]byte{0xFF}, width*height*4), 4*width); err != nil {
					t.Fatal(err)
				}
				if err := tex.Clear([4]float32{0.2, 0.4, 0.6, c.alpha}); err != nil {
					t.Fatal(err)
				}
				requirePixels(t, "after Clear", readTexture(t, tex, full, 4*width), width*height, c.want, 1)
			})
		}

		t.Run("without UsageRenderTarget", func(t *testing.T) {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
			requireD3D11Error(t, "Clear", tex.Clear([4]float32{0.2, 0.4, 0.6, 1}))
		})

		t.Run("NaN", func(t *testing.T) {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
			nan := float32(math.NaN())
			if err := tex.Clear([4]float32{nan, nan, nan, nan}); err != nil {
				t.Fatalf("Clear with NaN: %v", err)
			}
			if err := d.device.GetDeviceRemovedReason(); err != nil {
				t.Fatalf("the device is removed after Clear with NaN: %v", err)
			}
			if got := readTexture(t, tex, full, 4*width); len(got) != 4*width*height {
				t.Fatalf("Read after Clear with NaN returned %d bytes, want %d", len(got), 4*width*height)
			}

			// A normal clear works after the NaN clear.
			if err := tex.Clear([4]float32{0.2, 0.4, 0.6, 1}); err != nil {
				t.Fatalf("Clear after the NaN clear: %v", err)
			}
			requirePixels(t, "clear after the NaN clear", readTexture(t, tex, full, 4*width), width*height, [4]byte{51, 102, 153, 255}, 1)
		})
	})
}

func TestDevice3DResourceBGRAKeepsOrder(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 2, Height: 2, Format: gpu3d.FormatBGRA8, Usage: gpu3d.UsageSampled})

		src := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
		if err := tex.Update(image.Rect(0, 0, 2, 2), src, 8); err != nil {
			t.Fatal(err)
		}
		requireSameBytes(t, "BGRA8 whole texture", readTexture(t, tex, image.Rect(0, 0, 2, 2), 8), src)
		requireSameBytes(t, "BGRA8 texel at (1, 1)", readTexture(t, tex, image.Rect(1, 1, 2, 2), 4), src[12:16])
	})
}

func TestDevice3DResourceNewTextureZero(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		const width, height = 64, 64
		full := image.Rect(0, 0, width, height)
		zero := make([]byte, width*height*4)
		ones := bytes.Repeat([]byte{0xFF}, width*height*4)

		for _, usage := range []gpu3d.Usage{gpu3d.UsageSampled, gpu3d.UsageRenderTarget} {
			t.Run(fmt.Sprintf("usage %#x", usage), func(t *testing.T) {
				desc := gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: usage}
				first, err := d.NewTexture(desc)
				if err != nil {
					t.Fatal(err)
				}
				requireSameBytes(t, "new texture", readTexture(t, first.(*texture3D), full, 4*width), zero)
				first.Close()

				// Each cycle fills a texture and closes it, so Direct3D can reuse its memory.
				for i := 0; i < 20; i++ {
					c, err := d.NewTexture(desc)
					if err != nil {
						t.Fatalf("cycle %d: %v", i, err)
					}
					if err := c.Update(full, ones, 4*width); err != nil {
						t.Fatalf("cycle %d: %v", i, err)
					}
					c.Close()
				}

				again, err := d.NewTexture(desc)
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				requireSameBytes(t, "new texture after the cycles", readTexture(t, again.(*texture3D), full, 4*width), zero)
			})
		}
	})
}

func TestDevice3DResourceClosed(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		t.Run("buffer", func(t *testing.T) {
			d := openResourceDevice(t, opts)
			defer d.Close()

			gb, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
			if err != nil {
				t.Fatal(err)
			}
			gb.Close()
			requireD3D11Error(t, "Update after Close", gb.Update(0, []byte{1}))
			gb.Close()
			requireD3D11Error(t, "Update after the second Close", gb.Update(0, []byte{1}))
		})

		t.Run("texture", func(t *testing.T) {
			d := openResourceDevice(t, opts)
			defer d.Close()

			gt, err := d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
			if err != nil {
				t.Fatal(err)
			}
			gt.Close()
			requireD3D11Error(t, "Update after Close", gt.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 4))
			requireD3D11Error(t, "Clear after Close", gt.Clear([4]float32{}))
			_, err = gt.Read(image.Rect(0, 0, 1, 1), 4)
			requireD3D11Error(t, "Read after Close", err)
			gt.Close()
			_, err = gt.Read(image.Rect(0, 0, 1, 1), 4)
			requireD3D11Error(t, "Read after the second Close", err)
		})

		t.Run("device", func(t *testing.T) {
			d := openResourceDevice(t, opts)

			gb, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
			if err != nil {
				t.Fatal(err)
			}
			gt, err := d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget})
			if err != nil {
				t.Fatal(err)
			}
			d.Close()

			requireD3D11Error(t, "buffer Update after the device is closed", gb.Update(0, []byte{1}))
			requireD3D11Error(t, "texture Update after the device is closed", gt.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 4))
			requireD3D11Error(t, "texture Clear after the device is closed", gt.Clear([4]float32{}))
			_, err = gt.Read(image.Rect(0, 0, 1, 1), 4)
			requireD3D11Error(t, "texture Read after the device is closed", err)
			_, err = d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
			requireD3D11Error(t, "NewBuffer after the device is closed", err)
			_, err = d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
			requireD3D11Error(t, "NewTexture after the device is closed", err)

			// The resources close after the device without a crash, and a second Close does nothing.
			gb.Close()
			gt.Close()
			gb.Close()
			gt.Close()
		})
	})
}

func TestDevice3DResourceRemoved(t *testing.T) {
	// Only the WARP device is removed on purpose. A removed hardware device could disturb the display.
	d := openResourceDevice(t, Device3DOptions{WARP: true})

	gb, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gb.Close)
	gt, err := d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gt.Close)

	// The box ends one byte past the 16 byte buffer. The call reports nothing, and the WARP device is removed.
	box := _D3D11_BOX{left: 0, top: 0, front: 0, right: 17, bottom: 1, back: 1}
	src := make([]byte, 32)
	d.context.UpdateSubresource(unsafe.Pointer(gb.(*buffer3D).buf), 0, &box, unsafe.Pointer(&src[0]), 0, 0)
	d.context.Flush()
	if err := d.device.GetDeviceRemovedReason(); err == nil {
		t.Skip("the out-of-range UpdateSubresource did not remove the WARP device on this host")
	}

	requireRemovedError(t, "buffer Update", gb.Update(0, []byte{1}))
	requireRemovedError(t, "texture Clear", gt.Clear([4]float32{}))
	_, err = gt.Read(image.Rect(0, 0, 1, 1), 4)
	requireRemovedError(t, "texture Read", err)
	_, err = d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
	requireRemovedError(t, "NewBuffer", err)
	_, err = d.NewTexture(gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
	requireRemovedError(t, "NewTexture", err)
}

func TestDevice3DResourceSizes(t *testing.T) {
	forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
		t.Run("1 x 1", func(t *testing.T) {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
			if err := tex.Update(image.Rect(0, 0, 1, 1), []byte{1, 2, 3, 4}, 4); err != nil {
				t.Fatal(err)
			}
			requireSameBytes(t, "1 x 1 texture", readTexture(t, tex, image.Rect(0, 0, 1, 1), 4), []byte{1, 2, 3, 4})
		})

		t.Run("8192 x 1", func(t *testing.T) {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 8192, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
			p := patternBytes(8192 * 4)
			if err := tex.Update(image.Rect(0, 0, 8192, 1), p, 8192*4); err != nil {
				t.Fatal(err)
			}
			requireSameBytes(t, "8192 x 1 texture", readTexture(t, tex, image.Rect(0, 0, 8192, 1), 8192*4), p)
		})

		t.Run("1 x 8192", func(t *testing.T) {
			tex := mustTexture(t, d, gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled})
			p := patternBytes(8192 * 4)
			if err := tex.Update(image.Rect(0, 0, 1, 8192), p, 4); err != nil {
				t.Fatal(err)
			}
			requireSameBytes(t, "1 x 8192 texture", readTexture(t, tex, image.Rect(0, 0, 1, 8192), 4), p)
		})

		t.Run("descriptor errors", func(t *testing.T) {
			texDesc := gpu3d.TextureDesc{Width: 0, Height: 1, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}
			_, err := d.NewTexture(texDesc)
			requireValidationError(t, err, texDesc.Validate())

			bufDesc := gpu3d.BufferDesc{Size: 0, Usage: gpu3d.UsageVertex}
			_, err = d.NewBuffer(bufDesc)
			requireValidationError(t, err, bufDesc.Validate())
		})
	})
}

func TestDevice3DResourceReleases(t *testing.T) {
	forEachResourceOptions(t, func(t *testing.T, opts Device3DOptions) {
		// Create and close one device first, as TestDevice3DReleases does. Then take the baseline.
		openResourceDevice(t, opts).Close()
		wantDevice, wantAdapter := controlReleaseCounts(t, opts)

		d := openResourceDevice(t, opts)
		const width, height = 4, 4
		for i := 0; i < 100; i++ {
			b, err := d.NewBuffer(gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex | gpu3d.UsageIndex})
			if err != nil {
				t.Fatalf("buffer %d: %v", i, err)
			}
			b.Close()

			tex, err := d.NewTexture(gpu3d.TextureDesc{Width: width, Height: height, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled})
			if err != nil {
				t.Fatalf("texture %d: %v", i, err)
			}
			// Read creates and releases a staging texture. A leak of that texture raises the counts.
			if _, err := tex.Read(image.Rect(0, 0, width, height), 4*width); err != nil {
				t.Fatalf("Read %d: %v", i, err)
			}
			tex.Close()
		}

		gotDevice, gotAdapter := releaseCounts(t, d.device, d.Close)
		if gotDevice != wantDevice {
			t.Errorf("DXGI device has %d references after Close, want %d", gotDevice, wantDevice)
		}
		if gotAdapter != wantAdapter {
			t.Errorf("adapter has %d references after Close, want %d", gotAdapter, wantAdapter)
		}
	})
}
