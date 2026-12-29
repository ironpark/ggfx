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

package graphicsdriver

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestExternalFormatConstants(t *testing.T) {
	if IOSurfacePixelFormatBGRA != 0x42475241 {
		t.Fatalf("IOSurfacePixelFormatBGRA = 0x%08x, want 0x42475241", IOSurfacePixelFormatBGRA)
	}
	if IOSurfacePixelFormatRGBA != 0x52474241 {
		t.Fatalf("IOSurfacePixelFormatRGBA = 0x%08x, want 0x52474241", IOSurfacePixelFormatRGBA)
	}
	if DXGIFormatR8G8B8A8UNorm != 28 {
		t.Fatalf("DXGIFormatR8G8B8A8UNorm = %d, want 28", DXGIFormatR8G8B8A8UNorm)
	}
	if DXGIFormatB8G8R8A8UNorm != 87 {
		t.Fatalf("DXGIFormatB8G8R8A8UNorm = %d, want 87", DXGIFormatB8G8R8A8UNorm)
	}
	if DXGIFormatB8G8R8X8UNorm != 88 {
		t.Fatalf("DXGIFormatB8G8R8X8UNorm = %d, want 88", DXGIFormatB8G8R8X8UNorm)
	}

	if IOSurfacePixelFormatNV12Limited != 0x34323076 {
		t.Fatalf("IOSurfacePixelFormatNV12Limited = 0x%08x, want 0x34323076 ('420v')", IOSurfacePixelFormatNV12Limited)
	}
	if IOSurfacePixelFormatNV12Full != 0x34323066 {
		t.Fatalf("IOSurfacePixelFormatNV12Full = 0x%08x, want 0x34323066 ('420f')", IOSurfacePixelFormatNV12Full)
	}
	if DXGIFormatNV12 != 103 {
		t.Fatalf("DXGIFormatNV12 = %d, want 103", DXGIFormatNV12)
	}
	if DXGIFormatR8UNorm != 61 {
		t.Fatalf("DXGIFormatR8UNorm = %d, want 61", DXGIFormatR8UNorm)
	}
	if DXGIFormatR8G8UNorm != 49 {
		t.Fatalf("DXGIFormatR8G8UNorm = %d, want 49", DXGIFormatR8G8UNorm)
	}
	if DRMFormatNV12 != 0x3231564e {
		t.Fatalf("DRMFormatNV12 = 0x%08x, want 0x3231564e ('NV12')", DRMFormatNV12)
	}

	for _, f := range []uint32{IOSurfacePixelFormatBGRA, IOSurfacePixelFormatRGBA, IOSurfacePixelFormatNV12Limited, IOSurfacePixelFormatNV12Full} {
		if !IsSupportedIOSurfacePixelFormat(f) {
			t.Errorf("IsSupportedIOSurfacePixelFormat(0x%08x) = false, want true", f)
		}
	}
	for _, f := range []uint32{0, 0x78343230 /* 'x420': 10-bit */, 0x79343230 /* 'y420' */, 0x4C303038 /* 'L008' */, 0xFFFFFFFF} {
		if IsSupportedIOSurfacePixelFormat(f) {
			t.Errorf("IsSupportedIOSurfacePixelFormat(0x%08x) = true, want false", f)
		}
	}

	for _, f := range []uint32{DXGIFormatR8G8B8A8UNorm, DXGIFormatB8G8R8A8UNorm, DXGIFormatB8G8R8X8UNorm, DXGIFormatNV12} {
		if !IsSupportedD3DExternalDXGIFormat(f) {
			t.Errorf("IsSupportedD3DExternalDXGIFormat(%d) = false, want true", f)
		}
	}
	// The formats of the views of the planes of an NV12 texture are not formats to import.
	for _, f := range []uint32{0, 29, DXGIFormatR8UNorm, DXGIFormatR8G8UNorm, 104 /* P010 */, 0xFFFFFFFF} {
		if IsSupportedD3DExternalDXGIFormat(f) {
			t.Errorf("IsSupportedD3DExternalDXGIFormat(%d) = true, want false", f)
		}
	}
}

func TestValidateIOSurfaceDesc(t *testing.T) {
	if err := ValidateIOSurfaceDesc(IOSurfaceDesc{}); err == nil {
		t.Fatal("ValidateIOSurfaceDesc(zero) = nil, want error")
	}
	if err := ValidateIOSurfaceDesc(IOSurfaceDesc{Opaque: true}); err == nil {
		t.Fatal("ValidateIOSurfaceDesc(Surface=0, Opaque=true) = nil, want error")
	}
	if err := ValidateIOSurfaceDesc(IOSurfaceDesc{Surface: 1}); err != nil {
		t.Fatalf("ValidateIOSurfaceDesc(Surface=1) = %v, want nil", err)
	}
	if err := ValidateIOSurfaceDesc(IOSurfaceDesc{Surface: 0x1234, Opaque: true}); err != nil {
		t.Fatalf("ValidateIOSurfaceDesc(Surface=0x1234, Opaque=true) = %v, want nil", err)
	}
}

func TestValidateD3DSharedTextureDesc(t *testing.T) {
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{}); err == nil {
		t.Fatal("ValidateD3DSharedTextureDesc(zero) = nil, want error")
	}
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{Fence: 1, FenceValue: 5, Opaque: true}); err == nil {
		t.Fatal("ValidateD3DSharedTextureDesc(Handle=0) = nil, want error")
	}
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{Handle: 1}); err != nil {
		t.Fatalf("ValidateD3DSharedTextureDesc(Handle=1) = %v, want nil", err)
	}
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{Handle: 0x100, Fence: 0, FenceValue: 9, Opaque: true}); err != nil {
		t.Fatalf("ValidateD3DSharedTextureDesc(Handle=0x100, Fence=0) = %v, want nil", err)
	}
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{Handle: 0x100, Fence: 0x200, FenceValue: 42}); err != nil {
		t.Fatalf("ValidateD3DSharedTextureDesc(Handle+Fence) = %v, want nil", err)
	}
}

func TestExternalReleaseDispatcherEmptyAndNil(t *testing.T) {
	var d ExternalReleaseDispatcher
	d.Wait()
	d.Dispatch(nil)
	d.Dispatch([]func(){})
	d.Dispatch([]func(){nil, nil})
	d.DispatchOne(nil)
	d.Wait()
}

func TestExternalReleaseDispatcherSerializationAndOrder(t *testing.T) {
	var d ExternalReleaseDispatcher

	const total = 64
	var (
		inFlight atomic.Int32
		maxConc  atomic.Int32
		order    []int
	)

	makeCB := func(idx int) func() {
		return func() {
			cur := inFlight.Add(1)
			for {
				prev := maxConc.Load()
				if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
					break
				}
			}
			order = append(order, idx)
			inFlight.Add(-1)
		}
	}

	// Mix Dispatch (with embedded nils) and DispatchOne across multiple idle cycles.
	batch := []func(){nil, makeCB(0), nil, makeCB(1), makeCB(2)}
	d.Dispatch(batch)
	// Mutating caller slice after Dispatch must not affect queued callbacks.
	batch[1] = func() { t.Error("mutated caller slice executed") }
	for i := 3; i < total/2; i++ {
		d.DispatchOne(makeCB(i))
	}
	d.Wait()

	// Second idle cycle ensures the worker goroutine restarts cleanly after draining.
	second := make([]func(), 0, total-total/2)
	for i := total / 2; i < total; i++ {
		second = append(second, makeCB(i))
	}
	d.Dispatch(second)
	d.Wait()

	if maxConc.Load() != 1 {
		t.Fatalf("max concurrent callbacks = %d, want 1", maxConc.Load())
	}
	want := make([]int, total)
	for i := range total {
		want[i] = i
	}
	if !slices.Equal(order, want) {
		t.Fatalf("execution order = %v, want %v", order, want)
	}
}

func TestExternalReleaseDispatcherReentrancyAndNonBlocking(t *testing.T) {
	var d ExternalReleaseDispatcher

	gate := make(chan struct{})
	started := make(chan struct{})
	var events []string

	d.DispatchOne(func() {
		close(started)
		<-gate
		events = append(events, "first")
		// Reentrantly dispatch both single and batch callbacks from inside a callback.
		d.DispatchOne(func() {
			events = append(events, "reentrant-one")
		})
		d.Dispatch([]func(){
			func() { events = append(events, "reentrant-batch-1") },
			func() { events = append(events, "reentrant-batch-2") },
		})
	})

	<-started
	// Dispatch while the first callback is blocked must return immediately.
	d.DispatchOne(func() {
		events = append(events, "queued-while-blocked")
	})

	close(gate)
	d.Wait()

	want := []string{
		"first",
		"queued-while-blocked",
		"reentrant-one",
		"reentrant-batch-1",
		"reentrant-batch-2",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

func TestExternalReleaseDispatcherConcurrency(t *testing.T) {
	var d ExternalReleaseDispatcher

	const (
		producers = 8
		perProd   = 50
	)
	var (
		inFlight atomic.Int32
		executed atomic.Int64
		wg       sync.WaitGroup
	)
	for p := range producers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perProd {
				cb := func() {
					if cur := inFlight.Add(1); cur != 1 {
						t.Errorf("concurrent callback execution: inFlight=%d", cur)
					}
					executed.Add(1)
					inFlight.Add(-1)
				}
				if (id+i)%3 == 0 {
					d.Dispatch([]func(){nil, cb})
				} else {
					d.DispatchOne(cb)
				}
				if i%17 == 0 {
					d.Wait()
				}
			}
		}(p)
	}
	wg.Wait()
	d.Wait()

	if got, want := executed.Load(), int64(producers*perProd); got != want {
		t.Fatalf("executed = %d, want %d", got, want)
	}
}

func TestFixupExternalReadbackRGBA(t *testing.T) {
	const (
		w = 17
		h = 9
	)

	makeRowPixels := func(y int) []byte {
		row := make([]byte, w*4)
		for x := range w {
			off := x * 4
			row[off+0] = byte((x*7 + y*13 + 17) & 0xff) // B (or R)
			row[off+1] = byte((x*11 + y*5 + 34) & 0xff) // G
			row[off+2] = byte((x*3 + y*19 + 51) & 0xff) // R (or B)
			if (x+y)%2 == 0 {
				row[off+3] = 0x00 // explicit zero alpha to test forceOpaque
			} else {
				row[off+3] = byte((x*23 + y*29 + 1) & 0xff)
			}
		}
		return row
	}

	wantRowPixels := func(src []byte, swapRB, forceOpaque bool) []byte {
		out := slices.Clone(src)
		for i := 0; i < len(out); i += 4 {
			if swapRB {
				out[i], out[i+2] = out[i+2], out[i]
			}
			if forceOpaque {
				out[i+3] = 0xff
			}
		}
		return out
	}

	combos := []struct {
		name        string
		swapRB      bool
		forceOpaque bool
	}{
		{"noop", false, false},
		{"swapRB", true, false},
		{"forceOpaque", false, true},
		{"swapRB_and_forceOpaque", true, true},
	}

	for _, tc := range combos {
		t.Run("tight_"+tc.name, func(t *testing.T) {
			for _, stride := range []int{0, w * 4} {
				buf := make([]byte, w*h*4)
				want := make([]byte, w*h*4)
				for y := range h {
					src := makeRowPixels(y)
					copy(buf[y*w*4:], src)
					copy(want[y*w*4:], wantRowPixels(src, tc.swapRB, tc.forceOpaque))
				}
				FixupExternalReadbackRGBA(buf, w, h, stride, tc.swapRB, tc.forceOpaque)
				if !bytes.Equal(buf, want) {
					t.Fatalf("tight (stride=%d) mismatch", stride)
				}
			}
		})

		t.Run("padded_"+tc.name, func(t *testing.T) {
			const stride = 256
			const padSentinel = 0xA5
			buf := bytes.Repeat([]byte{padSentinel}, h*stride)
			want := bytes.Repeat([]byte{padSentinel}, h*stride)
			for y := range h {
				src := makeRowPixels(y)
				copy(buf[y*stride:], src)
				copy(want[y*stride:], wantRowPixels(src, tc.swapRB, tc.forceOpaque))
			}
			FixupExternalReadbackRGBA(buf, w, h, stride, tc.swapRB, tc.forceOpaque)
			if !bytes.Equal(buf, want) {
				t.Fatalf("padded rows mismatch (valid pixels or padding bytes corrupted)")
			}
		})

		t.Run("unpadded_last_row_"+tc.name, func(t *testing.T) {
			// Exact D3D12 GetCopyableFootprints layout: rows 0..h-2 padded to 256,
			// final row h-1 has only w*4 valid bytes with no trailing padding.
			const stride = 256
			const padSentinel = 0x5A
			totalBytes := (h-1)*stride + w*4
			buf := bytes.Repeat([]byte{padSentinel}, totalBytes)
			want := bytes.Repeat([]byte{padSentinel}, totalBytes)
			for y := range h {
				src := makeRowPixels(y)
				copy(buf[y*stride:], src)
				copy(want[y*stride:], wantRowPixels(src, tc.swapRB, tc.forceOpaque))
			}
			FixupExternalReadbackRGBA(buf, w, h, stride, tc.swapRB, tc.forceOpaque)
			if !bytes.Equal(buf, want) {
				t.Fatalf("unpadded last row mismatch")
			}
		})
	}

	// Single row with larger stride and unpadded buffer length == w*4.
	t.Run("single_row_unpadded", func(t *testing.T) {
		buf := []byte{17, 34, 51, 0, 10, 20, 30, 40}
		FixupExternalReadbackRGBA(buf, 2, 1, 256, true, true)
		want := []byte{51, 34, 17, 255, 30, 20, 10, 255}
		if !bytes.Equal(buf, want) {
			t.Fatalf("got %v, want %v", buf, want)
		}
	})

	// Tight buffer with trailing extra bytes leaves trailing bytes untouched.
	t.Run("tight_trailing_bytes_untouched", func(t *testing.T) {
		buf := []byte{17, 34, 51, 0, 0xDE, 0xAD, 0xBE, 0xEF}
		FixupExternalReadbackRGBA(buf, 1, 1, 4, true, true)
		want := []byte{51, 34, 17, 255, 0xDE, 0xAD, 0xBE, 0xEF}
		if !bytes.Equal(buf, want) {
			t.Fatalf("got %v, want %v", buf, want)
		}
	})

	// Zero dimensions are safe no-ops.
	FixupExternalReadbackRGBA(nil, 0, 9, 256, true, true)
	FixupExternalReadbackRGBA(nil, 17, 0, 256, true, true)
}

func TestFixupExternalReadbackRGBAPanicsOnInvalidBounds(t *testing.T) {
	expectPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic, got none", name)
				}
			}()
			fn()
		})
	}

	expectPanic("stride_too_small", func() {
		FixupExternalReadbackRGBA(make([]byte, 64), 4, 2, 12, true, false)
	})
	expectPanic("buffer_too_short_tight", func() {
		FixupExternalReadbackRGBA(make([]byte, 15), 4, 1, 16, false, true)
	})
	expectPanic("buffer_too_short_unpadded_last_row", func() {
		// Need 256 + 16 = 272 bytes, give 271.
		FixupExternalReadbackRGBA(make([]byte, 271), 4, 2, 256, true, true)
	})
}

// yuvCase is a matrix and a range, with Kr and Kb of the matrix from the ITU-R recommendation and
// the coefficients of the conversion as the literature gives them, to three or four decimals:
// those of Cr in R, of Cb and Cr in G, and of Cb in B, for samples and colors of one scale.
type yuvCase struct {
	name   string
	m      YUVMatrix
	r      YUVRange
	kr, kb float64
	rv     float64
	gu, gv float64
	bu     float64
}

var yuvCases = []yuvCase{
	{"BT601/limited", YUVMatrixBT601, YUVRangeLimited, 0.299, 0.114, 1.596, -0.392, -0.813, 2.017},
	{"BT601/full", YUVMatrixBT601, YUVRangeFull, 0.299, 0.114, 1.402, -0.3441, -0.7141, 1.772},
	{"BT709/limited", YUVMatrixBT709, YUVRangeLimited, 0.2126, 0.0722, 1.793, -0.213, -0.533, 2.112},
	{"BT709/full", YUVMatrixBT709, YUVRangeFull, 0.2126, 0.0722, 1.5748, -0.1873, -0.4681, 1.8556},
	{"BT2020/limited", YUVMatrixBT2020, YUVRangeLimited, 0.2627, 0.0593, 1.6787, -0.1873, -0.6504, 2.1418},
	{"BT2020/full", YUVMatrixBT2020, YUVRangeFull, 0.2627, 0.0593, 1.4746, -0.1646, -0.5714, 1.8814},
}

// yuvDecode applies rows, as YUVToRGBRows returns them and the NV12 shaders apply them, to the
// samples (y, cb, cr) in the scale of a byte.
func yuvDecode(rows [12]float32, y, cb, cr float64) (r, g, b float64) {
	yn, cbn, crn := y/255, cb/255, cr/255
	row := func(k int) float64 {
		return float64(rows[4*k])*yn + float64(rows[4*k+1])*cbn + float64(rows[4*k+2])*crn + float64(rows[4*k+3])
	}
	return row(0), row(1), row(2)
}

// yuvEncode is the forward conversion of the recommendations, written from their definition, not
// from the matrix under test: R'G'B' in [0, 1] to samples in the scale of a byte, not rounded.
func yuvEncode(c yuvCase, r, g, b float64) (y, cb, cr float64) {
	kg := 1 - c.kr - c.kb
	yp := c.kr*r + kg*g + c.kb*b
	pb := (b - yp) / (2 * (1 - c.kb))
	pr := (r - yp) / (2 * (1 - c.kr))
	if c.r == YUVRangeLimited {
		return 16 + 219*yp, 128 + 224*pb, 128 + 224*pr
	}
	return 255 * yp, 128 + 255*pb, 128 + 255*pr
}

func clamp01(v float64) float64 {
	return math.Min(math.Max(v, 0), 1)
}

func TestYUVToRGBRows(t *testing.T) {
	const eps = 1e-5
	near := func(t *testing.T, what string, r, g, b, wr, wg, wb, tolerance float64) {
		t.Helper()
		if math.Abs(r-wr) > tolerance || math.Abs(g-wg) > tolerance || math.Abs(b-wb) > tolerance {
			t.Errorf("%s = (%.6f, %.6f, %.6f), want (%.6f, %.6f, %.6f) within %g", what, r, g, b, wr, wg, wb, tolerance)
		}
	}

	for _, c := range yuvCases {
		t.Run(c.name, func(t *testing.T) {
			rows := YUVToRGBRows(c.m, c.r)

			// The coefficients are those of the literature.
			yScale := 1.0
			if c.r == YUVRangeLimited {
				yScale = 255.0 / 219.0 // 1.164
			}
			for _, w := range []struct {
				name      string
				got, want float64
			}{
				{"Y in R", float64(rows[0]), yScale},
				{"Cb in R", float64(rows[1]), 0},
				{"Cr in R", float64(rows[2]), c.rv},
				{"Y in G", float64(rows[4]), yScale},
				{"Cb in G", float64(rows[5]), c.gu},
				{"Cr in G", float64(rows[6]), c.gv},
				{"Y in B", float64(rows[8]), yScale},
				{"Cb in B", float64(rows[9]), c.bu},
				{"Cr in B", float64(rows[10]), 0},
			} {
				if math.Abs(w.got-w.want) > 1e-3 {
					t.Errorf("the coefficient of %s is %.5f, want %.4f", w.name, w.got, w.want)
				}
			}

			// Black, white and a gray: no chroma.
			black, white := 0.0, 255.0
			if c.r == YUVRangeLimited {
				black, white = 16, 235
			}
			r, g, b := yuvDecode(rows, black, 128, 128)
			near(t, "black", r, g, b, 0, 0, 0, eps)
			r, g, b = yuvDecode(rows, white, 128, 128)
			near(t, "white", r, g, b, 1, 1, 1, eps)
			for _, y := range []float64{black + 1, 100, 126, 180, white - 1} {
				want := (y - black) / (white - black)
				r, g, b = yuvDecode(rows, y, 128, 128)
				near(t, fmt.Sprintf("gray Y=%g", y), r, g, b, want, want, want, eps)
			}

			// The primaries, their complements and others, through the forward conversion of the
			// recommendation: the matrix is its inverse.
			for _, rgb := range [][3]float64{
				{1, 0, 0}, {0, 1, 0}, {0, 0, 1},
				{0, 1, 1}, {1, 0, 1}, {1, 1, 0},
				{0.5, 0.5, 0.5}, {0.25, 0.5, 0.75}, {0.9, 0.1, 0.4}, {0.02, 0.98, 0.5},
			} {
				y, cb, cr := yuvEncode(c, rgb[0], rgb[1], rgb[2])
				r, g, b := yuvDecode(rows, y, cb, cr)
				near(t, fmt.Sprintf("RGB %v as (%.3f, %.3f, %.3f)", rgb, y, cb, cr), r, g, b, rgb[0], rgb[1], rgb[2], eps)
			}

			// A primary is where the recommendation puts it.
			y, cb, cr := yuvEncode(c, 1, 0, 0)
			if c.r == YUVRangeLimited {
				if want := 16 + 219*c.kr; math.Abs(y-want) > 1e-9 || math.Abs(cr-240) > 1e-9 {
					t.Errorf("red is (Y %.4f, Cr %.4f), want (%.4f, 240)", y, cr, want)
				}
			} else if math.Abs(y-255*c.kr) > 1e-9 || math.Abs(cr-255.5) > 1e-9 {
				t.Errorf("red is (Y %.4f, Cr %.4f), want (%.4f, 255.5)", y, cr, 255*c.kr)
			}
			_ = cb

			// Samples of 8 bits and back: within 2/255 of the color they were made from.
			var worst float64
			for ri := 0; ri <= 255; ri += 5 {
				for gi := 0; gi <= 255; gi += 5 {
					for bi := 0; bi <= 255; bi += 5 {
						y, cb, cr := yuvEncode(c, float64(ri)/255, float64(gi)/255, float64(bi)/255)
						quantize := func(v float64) float64 { return math.Min(math.Max(math.Round(v), 0), 255) }
						r, g, b := yuvDecode(rows, quantize(y), quantize(cb), quantize(cr))
						// The shader clamps, and the render target rounds.
						for k, got := range [3]float64{r, g, b} {
							got8 := math.Round(clamp01(got) * 255)
							want8 := float64([3]int{ri, gi, bi}[k])
							worst = math.Max(worst, math.Abs(got8-want8))
						}
					}
				}
			}
			if worst > 2 {
				t.Errorf("the 8-bit round trip is off by %g/255, want at most 2/255", worst)
			}
		})
	}
}

// The three matrices, and the two ranges, are not one another: a mix-up shows.
func TestYUVToRGBRowsAreDistinct(t *testing.T) {
	type key struct {
		m YUVMatrix
		r YUVRange
	}
	rows := map[key][12]float32{}
	for _, c := range yuvCases {
		rows[key{c.m, c.r}] = YUVToRGBRows(c.m, c.r)
	}
	if len(rows) != 6 {
		t.Fatalf("%d combinations, want 6", len(rows))
	}
	// A saturated sample, decoded.
	const y, cb, cr = 120, 90, 200
	for a, ra := range rows {
		for b, rb := range rows {
			if a == b {
				continue
			}
			if ra == rb {
				t.Errorf("the rows of %v and %v are the same", a, b)
			}
			r0, g0, b0 := yuvDecode(ra, y, cb, cr)
			r1, g1, b1 := yuvDecode(rb, y, cb, cr)
			if d := math.Abs(r0-r1) + math.Abs(g0-g1) + math.Abs(b0-b1); d < 4.0/255 {
				t.Errorf("%v and %v decode (%d, %d, %d) alike: (%.4f, %.4f, %.4f) and (%.4f, %.4f, %.4f)", a, b, y, cb, cr, r0, g0, b0, r1, g1, b1)
			}
		}
	}

	// BT.601 against BT.709 on green, the classic: the same samples are greener with BT.709.
	_, g601, _ := yuvDecode(rows[key{YUVMatrixBT601, YUVRangeLimited}], 120, 90, 90)
	_, g709, _ := yuvDecode(rows[key{YUVMatrixBT709, YUVRangeLimited}], 120, 90, 90)
	if g709 >= g601 {
		t.Errorf("green of (120, 90, 90) is %.4f with BT.709 and %.4f with BT.601, want less with BT.709", g709, g601)
	}
}

// The defaults are BT.709 and limited range, and a value that is no constant counts as one.
func TestYUVToRGBRowsDefaults(t *testing.T) {
	want := YUVToRGBRows(YUVMatrixBT709, YUVRangeLimited)
	for _, c := range []struct {
		m YUVMatrix
		r YUVRange
	}{
		{YUVMatrixDefault, YUVRangeDefault},
		{YUVMatrixBT709, YUVRangeDefault},
		{YUVMatrixDefault, YUVRangeLimited},
		{YUVMatrix(200), YUVRange(200)},
	} {
		if got := YUVToRGBRows(c.m, c.r); got != want {
			t.Errorf("YUVToRGBRows(%d, %d) = %v, want those of BT.709 limited %v", c.m, c.r, got, want)
		}
	}
	if got := YUVToRGBRows(YUVMatrixDefault, YUVRangeFull); got != YUVToRGBRows(YUVMatrixBT709, YUVRangeFull) {
		t.Errorf("YUVToRGBRows(default, full) = %v, want those of BT.709 full", got)
	}
	if got := YUVToRGBRows(YUVMatrixBT601, YUVRangeDefault); got != YUVToRGBRows(YUVMatrixBT601, YUVRangeLimited) {
		t.Errorf("YUVToRGBRows(BT.601, default) = %v, want those of BT.601 limited", got)
	}
}

func TestYUVConstants(t *testing.T) {
	if YUVMatrixDefault != 0 || YUVMatrixBT601 != 1 || YUVMatrixBT709 != 2 || YUVMatrixBT2020 != 3 {
		t.Errorf("YUVMatrix constants = %d, %d, %d, %d, want 0, 1, 2, 3", YUVMatrixDefault, YUVMatrixBT601, YUVMatrixBT709, YUVMatrixBT2020)
	}
	if YUVRangeDefault != 0 || YUVRangeLimited != 1 || YUVRangeFull != 2 {
		t.Errorf("YUVRange constants = %d, %d, %d, want 0, 1, 2", YUVRangeDefault, YUVRangeLimited, YUVRangeFull)
	}
	// The pixel formats of the driver are as they were.
	if PixelFormatRGBA8 != 0 || PixelFormatA8 != 1 {
		t.Errorf("PixelFormatRGBA8, PixelFormatA8 = %d, %d, want 0, 1", PixelFormatRGBA8, PixelFormatA8)
	}
}

func TestValidateYUVOptions(t *testing.T) {
	for m := YUVMatrixDefault; m <= YUVMatrixBT2020; m++ {
		for r := YUVRangeDefault; r <= YUVRangeFull; r++ {
			if err := ValidateYUVOptions(m, r); err != nil {
				t.Errorf("ValidateYUVOptions(%d, %d) = %v, want nil", m, r, err)
			}
		}
	}
	for _, c := range []struct {
		m YUVMatrix
		r YUVRange
	}{
		{YUVMatrixBT2020 + 1, YUVRangeDefault},
		{YUVMatrixDefault, YUVRangeFull + 1},
		{255, YUVRangeLimited},
		{YUVMatrixBT709, 255},
		{4, 3},
	} {
		if err := ValidateYUVOptions(c.m, c.r); err == nil {
			t.Errorf("ValidateYUVOptions(%d, %d) = nil, want an error", c.m, c.r)
		}
	}
}

func TestResolveYUVOptions(t *testing.T) {
	for _, c := range []struct {
		name         string
		reqM         YUVMatrix
		reqR         YUVRange
		detM         YUVMatrix
		detR         YUVRange
		wantM        YUVMatrix
		wantR        YUVRange
		wantMatrixOf string
	}{
		{name: "nothing asked, nothing found", wantM: YUVMatrixBT709, wantR: YUVRangeLimited},
		{name: "found alone", detM: YUVMatrixBT601, detR: YUVRangeFull, wantM: YUVMatrixBT601, wantR: YUVRangeFull},
		{name: "asked alone", reqM: YUVMatrixBT2020, reqR: YUVRangeFull, wantM: YUVMatrixBT2020, wantR: YUVRangeFull},
		{name: "asked wins over found", reqM: YUVMatrixBT601, reqR: YUVRangeLimited, detM: YUVMatrixBT2020, detR: YUVRangeFull, wantM: YUVMatrixBT601, wantR: YUVRangeLimited},
		{name: "matrix asked, range found", reqM: YUVMatrixBT601, detM: YUVMatrixBT2020, detR: YUVRangeFull, wantM: YUVMatrixBT601, wantR: YUVRangeFull},
		{name: "range asked, matrix found", reqR: YUVRangeFull, detM: YUVMatrixBT2020, detR: YUVRangeLimited, wantM: YUVMatrixBT2020, wantR: YUVRangeFull},
		{name: "matrix found, range not", detM: YUVMatrixBT601, wantM: YUVMatrixBT601, wantR: YUVRangeLimited},
		{name: "range found, matrix not", detR: YUVRangeFull, wantM: YUVMatrixBT709, wantR: YUVRangeFull},
		{name: "invalid found", detM: 77, detR: 77, wantM: YUVMatrixBT709, wantR: YUVRangeLimited},
		{name: "invalid asked, valid found", reqM: 77, reqR: 77, detM: YUVMatrixBT601, detR: YUVRangeFull, wantM: YUVMatrixBT601, wantR: YUVRangeFull},
		{name: "invalid both", reqM: 4, reqR: 3, detM: 4, detR: 3, wantM: YUVMatrixBT709, wantR: YUVRangeLimited},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, r := ResolveYUVOptions(c.reqM, c.reqR, c.detM, c.detR)
			if m != c.wantM || r != c.wantR {
				t.Errorf("ResolveYUVOptions(%d, %d, %d, %d) = %d, %d, want %d, %d", c.reqM, c.reqR, c.detM, c.detR, m, r, c.wantM, c.wantR)
			}
			// What is resolved is neither a default nor invalid, and resolves to itself.
			if m == YUVMatrixDefault || r == YUVRangeDefault || ValidateYUVOptions(m, r) != nil {
				t.Errorf("ResolveYUVOptions gave %d, %d: a default or an invalid value", m, r)
			}
			if m2, r2 := ResolveYUVOptions(m, r, YUVMatrixBT601, YUVRangeFull); m2 != m || r2 != r {
				t.Errorf("the resolved %d, %d resolve again to %d, %d", m, r, m2, r2)
			}
		})
	}
}

func TestNV12Uniforms(t *testing.T) {
	if NV12UniformDwordCount != 16 {
		t.Fatalf("NV12UniformDwordCount = %d, want 16 (64 bytes)", NV12UniformDwordCount)
	}

	// The rows come first, as YUVToRGBRows gives them, as the bits of float32.
	for _, c := range yuvCases {
		u := NV12Uniforms(c.m, c.r, image.Rect(0, 0, 16, 16), 8, 8)
		rows := YUVToRGBRows(c.m, c.r)
		for k, v := range rows {
			if u[k] != math.Float32bits(v) {
				t.Errorf("%s: dword %d = %#x, want the bits of %g (%#x)", c.name, k, u[k], v, math.Float32bits(v))
			}
		}
	}
	// With the defaults, those of BT.709 limited.
	def := NV12Uniforms(YUVMatrixDefault, YUVRangeDefault, image.Rect(0, 0, 16, 16), 8, 8)
	if want := NV12Uniforms(YUVMatrixBT709, YUVRangeLimited, image.Rect(0, 0, 16, 16), 8, 8); def != want {
		t.Errorf("NV12Uniforms with the defaults = %v, want those of BT.709 limited %v", def, want)
	}

	// The chroma texels a draw may read, inclusive: (minU, minV, maxU, maxV).
	for _, c := range []struct {
		name     string
		r        image.Rectangle
		uvW, uvH int
		want     [4]float32
	}{
		// Even sizes.
		{"1920x1088 whole", image.Rect(0, 0, 1920, 1088), 960, 544, [4]float32{0, 0, 959, 543}},
		{"1920x1088 without its padding rows", image.Rect(0, 0, 1920, 1080), 960, 544, [4]float32{0, 0, 959, 539}},
		{"2x2", image.Rect(0, 0, 2, 2), 1, 1, [4]float32{0, 0, 0, 0}},
		{"4x4 whole", image.Rect(0, 0, 4, 4), 2, 2, [4]float32{0, 0, 1, 1}},
		// Sub-images: the chroma texels under their pixels, which those of their neighbors share
		// where an edge is odd.
		{"aligned quadrant", image.Rect(2, 2, 4, 4), 2, 2, [4]float32{1, 1, 1, 1}},
		{"first quadrant", image.Rect(0, 0, 2, 2), 2, 2, [4]float32{0, 0, 0, 0}},
		{"odd origin", image.Rect(1, 1, 3, 3), 2, 2, [4]float32{0, 0, 1, 1}},
		{"one pixel, even", image.Rect(6, 4, 7, 5), 8, 8, [4]float32{3, 2, 3, 2}},
		{"one pixel, odd", image.Rect(7, 5, 8, 6), 8, 8, [4]float32{3, 2, 3, 2}},
		{"row of a 640x480", image.Rect(0, 100, 640, 101), 320, 240, [4]float32{0, 50, 319, 50}},
		{"interior", image.Rect(100, 50, 301, 151), 320, 240, [4]float32{50, 25, 150, 75}},
		// Odd sizes, as an IOSurface may have: the chroma plane is half, rounded up.
		{"5x3 whole", image.Rect(0, 0, 5, 3), 3, 2, [4]float32{0, 0, 2, 1}},
		{"5x3 last column and row", image.Rect(4, 2, 5, 3), 3, 2, [4]float32{2, 1, 2, 1}},
		{"5x3 inner", image.Rect(1, 1, 4, 3), 3, 2, [4]float32{0, 0, 1, 1}},
		{"1x1", image.Rect(0, 0, 1, 1), 1, 1, [4]float32{0, 0, 0, 0}},
		{"1919x1079 whole", image.Rect(0, 0, 1919, 1079), 960, 540, [4]float32{0, 0, 959, 539}},
		// What is not a region of the image stays within the plane, in order.
		{"empty", image.Rectangle{}, 4, 4, [4]float32{0, 0, 0, 0}},
		{"empty inside", image.Rect(6, 6, 6, 6), 4, 4, [4]float32{3, 3, 3, 3}},
		{"larger than the image", image.Rect(-4, -6, 100, 100), 3, 2, [4]float32{0, 0, 2, 1}},
		{"past the image", image.Rect(50, 50, 60, 60), 3, 2, [4]float32{2, 1, 2, 1}},
		{"before the image", image.Rect(-9, -9, -3, -3), 3, 2, [4]float32{0, 0, 0, 0}},
		{"no chroma plane", image.Rect(0, 0, 4, 4), 0, 0, [4]float32{0, 0, 0, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := NV12Uniforms(YUVMatrixBT709, YUVRangeLimited, c.r, c.uvW, c.uvH)
			var got [4]float32
			for k := range got {
				got[k] = math.Float32frombits(u[12+k])
			}
			if got != c.want {
				t.Errorf("NV12Uniforms(%v, %dx%d) clamps chroma to %v, want %v", c.r, c.uvW, c.uvH, got, c.want)
			}
			if got[0] > got[2] || got[1] > got[3] {
				t.Errorf("the bounds %v are not in order", got)
			}
		})
	}

	// Every luma pixel of a region reads a chroma texel within the bounds, and the bounds are
	// tight: their corners are read. The shader reads the texel at floor(p * 0.5) for a pixel
	// centered at p, clamped to the bounds.
	for _, size := range []image.Point{{8, 8}, {7, 5}, {1, 9}, {2, 2}} {
		uvW, uvH := (size.X+1)/2, (size.Y+1)/2
		for x0 := 0; x0 < size.X; x0++ {
			for x1 := x0 + 1; x1 <= size.X; x1++ {
				r := image.Rect(x0, 0, x1, size.Y)
				u := NV12Uniforms(YUVMatrixBT709, YUVRangeLimited, r, uvW, uvH)
				minU, maxU := math.Float32frombits(u[12]), math.Float32frombits(u[14])
				first := float32(math.Floor((float64(x0) + 0.5) * 0.5))
				last := float32(math.Floor((float64(x1-1) + 0.5) * 0.5))
				if minU != first || maxU != last {
					t.Errorf("%v of %v: the chroma bounds are [%g, %g], want [%g, %g]", r, size, minU, maxU, first, last)
				}
				if maxU > float32(uvW-1) {
					t.Errorf("%v of %v: the bound %g is outside the %d texels of the plane", r, size, maxU, uvW)
				}
			}
		}
	}
}

type disposeCountImage struct {
	Image
	disposals int
}

func (i *disposeCountImage) Dispose() {
	i.disposals++
}

func TestExternalImageResult(t *testing.T) {
	y, uv := &disposeCountImage{}, &disposeCountImage{}

	one := ExternalImageResult{Image: y, Width: 4, Height: 4}
	if one.IsNV12() {
		t.Error("a result of one image is NV12")
	}
	two := ExternalImageResult{Image: y, UVImage: uv, Width: 4, Height: 4, UVWidth: 2, UVHeight: 2}
	if !two.IsNV12() {
		t.Error("a result of two images is not NV12")
	}

	// A zero result has nothing to dispose.
	ExternalImageResult{}.Dispose()

	two.Dispose()
	if y.disposals != 1 || uv.disposals != 1 {
		t.Errorf("Dispose disposed the Y plane %d times and the chroma plane %d times, want once each", y.disposals, uv.disposals)
	}
	// A result with a chroma plane alone, which no import gives, still has it disposed.
	ExternalImageResult{UVImage: uv}.Dispose()
	if uv.disposals != 2 {
		t.Errorf("Dispose left a chroma plane without a Y plane undisposed")
	}
}

// The matrix and the range are checked whatever the format is, which is not known yet.
func TestValidateExternalDescsCheckYUVOptions(t *testing.T) {
	for _, c := range []struct {
		m  YUVMatrix
		r  YUVRange
		ok bool
	}{
		{YUVMatrixDefault, YUVRangeDefault, true},
		{YUVMatrixBT601, YUVRangeFull, true},
		{YUVMatrixBT2020, YUVRangeLimited, true},
		{YUVMatrixBT2020 + 1, YUVRangeDefault, false},
		{YUVMatrixDefault, YUVRangeFull + 1, false},
		{255, 255, false},
	} {
		for name, err := range map[string]error{
			"ValidateIOSurfaceDesc":        ValidateIOSurfaceDesc(IOSurfaceDesc{Surface: 1, YUVMatrix: c.m, YUVRange: c.r}),
			"ValidateD3DSharedTextureDesc": ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{Handle: 1, YUVMatrix: c.m, YUVRange: c.r}),
			"ValidateDMABufDesc": ValidateDMABufDesc(DMABufDesc{
				Width: 4, Height: 4, FourCC: DRMFormatARGB8888, SyncFileFD: -1,
				Planes:    []DMABufPlane{{FD: 3, Stride: 16}},
				YUVMatrix: c.m, YUVRange: c.r,
			}, 0),
		} {
			if (err == nil) != c.ok {
				t.Errorf("%s with matrix %d and range %d = %v, want ok = %t", name, c.m, c.r, err, c.ok)
			}
		}
	}
	// A handle that is missing is still what is wrong first.
	if err := ValidateIOSurfaceDesc(IOSurfaceDesc{YUVMatrix: YUVMatrixBT601}); err == nil {
		t.Error("ValidateIOSurfaceDesc without a surface = nil")
	}
	if err := ValidateD3DSharedTextureDesc(D3DSharedTextureDesc{YUVRange: YUVRangeFull}); err == nil {
		t.Error("ValidateD3DSharedTextureDesc without a handle = nil")
	}
}

func TestValidateDMABufDescNV12(t *testing.T) {
	const mod = 0x0100000000000002
	valid := func() DMABufDesc {
		return DMABufDesc{
			Width:      1920,
			Height:     1080,
			FourCC:     DRMFormatNV12,
			SyncFileFD: -1,
			Planes: []DMABufPlane{
				{FD: 7, Stride: 1920, Offset: 0, Modifier: mod},
				// A row of interleaved Cb, Cr at half the width is as many bytes as one of Y.
				{FD: 7, Stride: 1920, Offset: 1920 * 1080, Modifier: mod},
			},
		}
	}

	good := []struct {
		name   string
		mutate func(*DMABufDesc)
	}{
		{"1920x1080", func(d *DMABufDesc) {}},
		{"padded strides", func(d *DMABufDesc) { d.Planes[0].Stride, d.Planes[1].Stride = 2048, 2048 }},
		{"1920x1088 padded frame", func(d *DMABufDesc) { d.Height = 1088; d.Planes[1].Offset = 1920 * 1088 }},
		{"2x2", func(d *DMABufDesc) {
			d.Width, d.Height = 2, 2
			d.Planes[0].Stride, d.Planes[1].Stride = 2, 2
		}},
		{"linear modifier", func(d *DMABufDesc) { d.Planes[0].Modifier, d.Planes[1].Modifier = 0, 0 }},
		{"planes in two objects", func(d *DMABufDesc) { d.Planes[1].FD, d.Planes[1].Offset = 8, 0 }},
		{"sync file", func(d *DMABufDesc) { d.SyncFileFD = 11 }},
		{"as large as the limit", func(d *DMABufDesc) {
			d.Width, d.Height = 4096, 4096
			d.Planes[0].Stride, d.Planes[1].Stride = 4096, 4096
		}},
		{"BT.601 full", func(d *DMABufDesc) { d.YUVMatrix, d.YUVRange = YUVMatrixBT601, YUVRangeFull }},
		{"BT.2020 limited", func(d *DMABufDesc) { d.YUVMatrix, d.YUVRange = YUVMatrixBT2020, YUVRangeLimited }},
	}
	for _, tc := range good {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			d := valid()
			tc.mutate(&d)
			if err := ValidateDMABufDesc(d, 4096); err != nil {
				t.Errorf("ValidateDMABufDesc(%+v) = %v, want nil", d, err)
			}
		})
	}

	bad := []struct {
		name   string
		mutate func(*DMABufDesc)
	}{
		{"odd width", func(d *DMABufDesc) { d.Width = 1919 }},
		{"odd height", func(d *DMABufDesc) { d.Height = 1079 }},
		{"1x1", func(d *DMABufDesc) { d.Width, d.Height = 1, 1 }},
		{"zero size", func(d *DMABufDesc) { d.Width, d.Height = 0, 0 }},
		{"negative width", func(d *DMABufDesc) { d.Width = -2 }},
		{"exceeds the limit", func(d *DMABufDesc) { d.Width = 4098; d.Planes[0].Stride, d.Planes[1].Stride = 4098, 4098 }},
		{"one plane", func(d *DMABufDesc) { d.Planes = d.Planes[:1] }},
		{"three planes", func(d *DMABufDesc) {
			d.Planes = append(d.Planes, DMABufPlane{FD: 7, Stride: 1920, Modifier: mod})
		}},
		{"no plane", func(d *DMABufDesc) { d.Planes = nil }},
		{"Y stride too small", func(d *DMABufDesc) { d.Planes[0].Stride = 1919 }},
		{"chroma stride too small", func(d *DMABufDesc) { d.Planes[1].Stride = 1919 }},
		// The stride of the chroma plane is in bytes, not in texels of two.
		{"chroma stride of half the width", func(d *DMABufDesc) { d.Planes[1].Stride = 960 }},
		{"chroma stride zero", func(d *DMABufDesc) { d.Planes[1].Stride = 0 }},
		{"implicit modifier", func(d *DMABufDesc) {
			d.Planes[0].Modifier, d.Planes[1].Modifier = DRMFormatModInvalid, DRMFormatModInvalid
		}},
		{"modifiers differ", func(d *DMABufDesc) { d.Planes[1].Modifier = mod + 1 }},
		{"negative Y FD", func(d *DMABufDesc) { d.Planes[0].FD = -1 }},
		{"negative chroma FD", func(d *DMABufDesc) { d.Planes[1].FD = -1 }},
		{"invalid sync file", func(d *DMABufDesc) { d.SyncFileFD = -2 }},
		{"invalid matrix", func(d *DMABufDesc) { d.YUVMatrix = YUVMatrixBT2020 + 1 }},
		{"invalid range", func(d *DMABufDesc) { d.YUVRange = YUVRangeFull + 1 }},
	}
	for _, tc := range bad {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			d := valid()
			tc.mutate(&d)
			if err := ValidateDMABufDesc(d, 4096); err == nil {
				t.Errorf("ValidateDMABufDesc(%+v) = nil, want an error", d)
			}
		})
	}

	// An RGBA buffer is held to what it was: 4 bytes a pixel in its first plane, of any even or
	// odd size.
	rgba := DMABufDesc{
		Width: 641, Height: 479, FourCC: DRMFormatXRGB8888, SyncFileFD: -1,
		Planes: []DMABufPlane{{FD: 3, Stride: 641 * 4}},
	}
	if err := ValidateDMABufDesc(rgba, 4096); err != nil {
		t.Errorf("ValidateDMABufDesc of an odd-sized RGBA buffer = %v, want nil", err)
	}
	rgba.Planes[0].Stride = 641
	if err := ValidateDMABufDesc(rgba, 4096); err == nil {
		t.Error("ValidateDMABufDesc of an RGBA buffer with a stride of a byte a pixel = nil, want an error")
	}
}
