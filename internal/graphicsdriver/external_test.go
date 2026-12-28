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

	for _, f := range []uint32{IOSurfacePixelFormatBGRA, IOSurfacePixelFormatRGBA} {
		if !IsSupportedIOSurfacePixelFormat(f) {
			t.Errorf("IsSupportedIOSurfacePixelFormat(0x%08x) = false, want true", f)
		}
	}
	for _, f := range []uint32{0, 0x34323076 /* '420v' */, 0x34323066 /* '420f' */, 0xFFFFFFFF} {
		if IsSupportedIOSurfacePixelFormat(f) {
			t.Errorf("IsSupportedIOSurfacePixelFormat(0x%08x) = true, want false", f)
		}
	}

	for _, f := range []uint32{DXGIFormatR8G8B8A8UNorm, DXGIFormatB8G8R8A8UNorm, DXGIFormatB8G8R8X8UNorm} {
		if !IsSupportedD3DExternalDXGIFormat(f) {
			t.Errorf("IsSupportedD3DExternalDXGIFormat(%d) = false, want true", f)
		}
	}
	for _, f := range []uint32{0, 29, 103 /* NV12 */, 104 /* P010 */, 0xFFFFFFFF} {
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
