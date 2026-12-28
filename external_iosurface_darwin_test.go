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

//go:build darwin && !ios

package ggfx_test

import (
	"bytes"
	"image"
	"image/color"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/render"
)

const (
	testIOSurfaceBGRA uint32 = 0x42475241 // 'BGRA'
	testIOSurfaceRGBA uint32 = 0x52474241 // 'RGBA'
)

var testIOSurfaceFns struct {
	once sync.Once
	err  error

	create, isInUse, lock, unlock, baseAddress, bytesPerRow uintptr
	cfRelease, dictCreate, dictSet, numCreate               uintptr
	keyCallbacks, valueCallbacks                            uintptr
	kWidth, kHeight, kBytesPerElement, kPixelFormat         uintptr
	kSRGB                                                   uintptr
}

func loadTestIOSurfaceFns(t *testing.T) {
	t.Helper()
	testIOSurfaceFns.once.Do(func() {
		f := &testIOSurfaceFns
		libs := map[string]uintptr{}
		for _, path := range []string{
			"/System/Library/Frameworks/IOSurface.framework/IOSurface",
			"/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
			"/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		} {
			lib, err := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
			if err != nil {
				f.err = err
				return
			}
			libs[path] = lib
		}
		sym := func(fw, name string) uintptr {
			p, err := purego.Dlsym(libs["/System/Library/Frameworks/"+fw+".framework/"+fw], name)
			if err != nil && f.err == nil {
				f.err = err
			}
			return p
		}
		symConst := func(fw, name string) uintptr {
			p := sym(fw, name)
			if p == 0 {
				return 0
			}
			return **(**uintptr)(unsafe.Pointer(&p))
		}
		f.create = sym("IOSurface", "IOSurfaceCreate")
		f.isInUse = sym("IOSurface", "IOSurfaceIsInUse")
		f.lock = sym("IOSurface", "IOSurfaceLock")
		f.unlock = sym("IOSurface", "IOSurfaceUnlock")
		f.baseAddress = sym("IOSurface", "IOSurfaceGetBaseAddress")
		f.bytesPerRow = sym("IOSurface", "IOSurfaceGetBytesPerRow")
		f.kWidth = symConst("IOSurface", "kIOSurfaceWidth")
		f.kHeight = symConst("IOSurface", "kIOSurfaceHeight")
		f.kBytesPerElement = symConst("IOSurface", "kIOSurfaceBytesPerElement")
		f.kPixelFormat = symConst("IOSurface", "kIOSurfacePixelFormat")
		f.cfRelease = sym("CoreFoundation", "CFRelease")
		f.dictCreate = sym("CoreFoundation", "CFDictionaryCreateMutable")
		f.dictSet = sym("CoreFoundation", "CFDictionarySetValue")
		f.numCreate = sym("CoreFoundation", "CFNumberCreate")
		f.keyCallbacks = sym("CoreFoundation", "kCFTypeDictionaryKeyCallBacks")
		f.valueCallbacks = sym("CoreFoundation", "kCFTypeDictionaryValueCallBacks")
		f.kSRGB = symConst("CoreGraphics", "kCGColorSpaceSRGB")
	})
	if testIOSurfaceFns.err != nil {
		t.Fatalf("load IOSurface frameworks: %v", testIOSurfaceFns.err)
	}
}

func makeRootTestIOSurface(t *testing.T, w, h int, pf uint32, bpe int) uintptr {
	t.Helper()
	loadTestIOSurfaceFns(t)
	f := &testIOSurfaceFns
	const cfNumberSInt32Type = 3
	num := func(v int32) uintptr {
		r, _, _ := purego.SyscallN(f.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&v)))
		return r
	}
	dict, _, _ := purego.SyscallN(f.dictCreate, 0, 0, f.keyCallbacks, f.valueCallbacks)
	defer purego.SyscallN(f.cfRelease, dict)
	kvs := [][2]uintptr{
		{f.kWidth, num(int32(w))},
		{f.kHeight, num(int32(h))},
		{f.kBytesPerElement, num(int32(bpe))},
	}
	if pf != 0 {
		kvs = append(kvs, [2]uintptr{f.kPixelFormat, num(int32(pf))})
	}
	for _, kv := range kvs {
		purego.SyscallN(f.dictSet, dict, kv[0], kv[1])
		purego.SyscallN(f.cfRelease, kv[1])
	}
	surf, _, _ := purego.SyscallN(f.create, dict)
	if surf == 0 {
		t.Fatalf("IOSurfaceCreate(%dx%d, pf=0x%08x, bpe=%d) returned 0", w, h, pf, bpe)
	}
	t.Cleanup(func() {
		purego.SyscallN(f.cfRelease, surf)
	})
	return surf
}

func rootIOSurfaceInUse(surf uintptr) bool {
	r, _, _ := purego.SyscallN(testIOSurfaceFns.isInUse, surf)
	return r&0xff != 0
}

func fillRootTestIOSurface(t *testing.T, surf uintptr, w, h int, pf uint32, opaque bool) []byte {
	t.Helper()
	f := &testIOSurfaceFns
	if r, _, _ := purego.SyscallN(f.lock, surf, 0, 0); int32(r) != 0 {
		t.Fatalf("IOSurfaceLock failed: %d", int32(r))
	}
	defer purego.SyscallN(f.unlock, surf, 0, 0)
	base, _, _ := purego.SyscallN(f.baseAddress, surf)
	stride, _, _ := purego.SyscallN(f.bytesPerRow, surf)
	mem := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), int(stride)*h)
	want := make([]byte, w*h*4)
	isBGRA := pf == testIOSurfaceBGRA

	for y := range h {
		for x := range w {
			var b0, b1, b2, b3 byte
			if x == 0 && y == 0 {
				b0, b1, b2, b3 = 17, 34, 51, 0
			} else {
				b0 = byte((17 + x*9 + y*5) & 0xff)
				b1 = byte((34 + x*3 + y*13) & 0xff)
				b2 = byte((51 + x*11 + y*7) & 0xff)
				b3 = byte((x*15 + y*23) & 0xff)
				if x == w-1 && y == h-1 {
					b3 = 0
				}
			}
			srcOff := y*int(stride) + x*4
			mem[srcOff+0] = b0
			mem[srcOff+1] = b1
			mem[srcOff+2] = b2
			mem[srcOff+3] = b3

			dstOff := (y*w + x) * 4
			if isBGRA {
				want[dstOff+0] = b2
				want[dstOff+1] = b1
				want[dstOff+2] = b0
			} else {
				want[dstOff+0] = b0
				want[dstOff+1] = b1
				want[dstOff+2] = b2
			}
			if opaque {
				want[dstOff+3] = 0xff
			} else {
				want[dstOff+3] = b3
			}
		}
	}
	return want
}

func requireIOSurfaceSupport(t *testing.T) host.IOSurfaceInfo {
	t.Helper()
	info := host.QueryIOSurfaceInfo()
	if !info.Available {
		if host.CurrentDriver().Library == host.GraphicsLibraryOpenGL {
			t.Skip("active driver is OpenGL, not Metal")
		}
		t.Skipf("active driver (%s) does not advertise IOSurface import", host.CurrentDriver().Library)
	}
	return info
}

func TestExternalIOSurfaceQueryInfo(t *testing.T) {
	info := requireIOSurfaceSupport(t)
	if !slices.Contains(info.PixelFormats, testIOSurfaceBGRA) {
		t.Errorf("PixelFormats %v missing 'BGRA'", info.PixelFormats)
	}
	if !slices.Contains(info.PixelFormats, testIOSurfaceRGBA) {
		t.Errorf("PixelFormats %v missing 'RGBA'", info.PixelFormats)
	}
	if info.SupportsSharedEvent {
		t.Error("SupportsSharedEvent = true, want false in v1")
	}
	if info.MaxImageSize <= 0 {
		t.Errorf("MaxImageSize = %d, want > 0", info.MaxImageSize)
	}
}

func TestExternalIOSurfaceOddSizeDrawReadPixelsAndAt(t *testing.T) {
	info := requireIOSurfaceSupport(t)
	const w, h = 17, 9

	for _, fc := range []struct {
		name string
		pf   uint32
	}{
		{"BGRA", testIOSurfaceBGRA},
		{"RGBA", testIOSurfaceRGBA},
	} {
		for _, opaque := range []bool{false, true} {
			name := fc.name
			if opaque {
				name += "_Opaque"
			} else {
				name += "_Alpha"
			}
			t.Run(name, func(t *testing.T) {
				if opaque && !info.SupportsOpaque {
					t.Skip("SupportsOpaque is false")
				}
				surf := makeRootTestIOSurface(t, w, h, fc.pf, 4)
				want := fillRootTestIOSurface(t, surf, w, h, fc.pf, opaque)

				released := make(chan struct{}, 1)
				img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{
					Surface: surf,
					Opaque:  opaque,
				}, func() {
					released <- struct{}{}
				})
				if err != nil {
					t.Fatalf("NewExternalIOSurfaceImage: %v", err)
				}
				if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
					t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
				}
				if !rootIOSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = false immediately after import")
				}

				// Direct ReadPixels and At on the external image (verifies NO double R/B swap on Apple Silicon
				// and alpha == 0xFF when Opaque: true).
				gotPix := make([]byte, w*h*4)
				img.ReadPixels(gotPix)
				if !bytes.Equal(gotPix, want) {
					t.Fatalf("external ReadPixels mismatch at (0,0): got %v want %v", gotPix[:4], want[:4])
				}

				checkAt := func(label string, target *ggfx.Image, x, y int) {
					t.Helper()
					off := (y*w + x) * 4
					wantC := color.RGBA{R: want[off], G: want[off+1], B: want[off+2], A: want[off+3]}
					if gotC := target.At(x, y); gotC != wantC {
						t.Fatalf("%s.At(%d,%d) = %v, want %v", label, x, y, gotC, wantC)
					}
				}
				checkAt("external", img, 0, 0)
				checkAt("external", img, w-1, h-1)

				// Draw external image into a regular 17x9 target with BlendCopy and verify pixels.
				dst := ggfx.NewImage(w, h)
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{}
				op.Blend = ggfx.BlendCopy
				dst.DrawImage(img, op)

				dstPix := make([]byte, w*h*4)
				dst.ReadPixels(dstPix)
				if !bytes.Equal(dstPix, want) {
					t.Fatalf("drawn dst ReadPixels mismatch at (0,0): got %v want %v", dstPix[:4], want[:4])
				}
				checkAt("dst", dst, 0, 0)
				checkAt("dst", dst, w-1, h-1)

				// ClearDepth on external image is a no-op (must NOT panic).
				img.ClearDepth(1.0)

				// Read-only mutations must panic with neutral "external image" message.
				assertPanicsExternal := func(opName string, fn func()) {
					t.Helper()
					defer func() {
						r := recover()
						if r == nil {
							t.Errorf("%s on external image did not panic", opName)
							return
						}
						if msg, ok := r.(string); !ok || !strings.Contains(msg, "external image") {
							t.Errorf("%s panic = %v, want substring %q", opName, r, "external image")
						}
					}()
					fn()
				}
				assertPanicsExternal("WritePixels", func() { img.WritePixels(make([]byte, w*h*4)) })
				assertPanicsExternal("Fill", func() { img.Fill(color.White) })
				assertPanicsExternal("Clear", func() { img.Clear() })
				assertPanicsExternal("Set", func() { img.Set(0, 0, color.White) })
				assertPanicsExternal("DrawImage(dst=ext)", func() { img.DrawImage(dst, nil) })

				img.Deallocate()
				// Flush the frame's disposal via ReadPixels on dst or flush below; wait for release in idle test.
				_ = released
			})
		}
	}
}

func TestExternalIOSurfaceMidFrameReadPixelsRedrawAndDispose(t *testing.T) {
	requireIOSurfaceSupport(t)
	const w, h = 17, 9
	surf := makeRootTestIOSurface(t, w, h, testIOSurfaceBGRA, 4)
	want := fillRootTestIOSurface(t, surf, w, h, testIOSurfaceBGRA, true)

	released := make(chan struct{}, 1)
	img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{
		Surface: surf,
		Opaque:  true,
	}, func() {
		released <- struct{}{}
	})
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage: %v", err)
	}

	dst1 := ggfx.NewImage(w, h)
	defer dst1.Deallocate()
	dst2 := ggfx.NewImage(w, h)
	defer dst2.Deallocate()

	op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy}
	dst1.DrawImage(img, op)
	// Mid-frame ReadPixels forces an intermediate command buffer commit.
	got1 := make([]byte, w*h*4)
	dst1.ReadPixels(got1)
	if !bytes.Equal(got1, want) {
		t.Fatalf("dst1 mismatch: got %v want %v", got1[:4], want[:4])
	}
	// Redraw after mid-frame commit, then Deallocate.
	dst2.DrawImage(img, op)
	got2 := make([]byte, w*h*4)
	dst2.ReadPixels(got2)
	if !bytes.Equal(got2, want) {
		t.Fatalf("dst2 mismatch: got %v want %v", got2[:4], want[:4])
	}
	img.Deallocate()

	// Temporarily end MainInFrame's open frame so disposal flushes cleanly and we observe release.
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame restore: %v", err)
		}
	}()
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for onRelease after mid-frame ReadPixels + redraw + Deallocate")
	}
	if rootIOSurfaceInUse(surf) {
		t.Fatal("IOSurfaceIsInUse = true after onRelease fired")
	}
}

func TestExternalIOSurfaceNilCallbackIdleAutoReclaim(t *testing.T) {
	requireIOSurfaceSupport(t)
	const w, h = 17, 9
	surf := makeRootTestIOSurface(t, w, h, testIOSurfaceBGRA, 4)
	want := fillRootTestIOSurface(t, surf, w, h, testIOSurfaceBGRA, false)

	// Import with onRelease == nil!
	img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{
		Surface: surf,
		Opaque:  false,
	}, nil)
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage: %v", err)
	}
	if !rootIOSurfaceInUse(surf) {
		t.Fatal("IOSurfaceIsInUse = false after import")
	}

	dst := ggfx.NewImage(w, h)
	defer dst.Deallocate()
	dst.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy})
	got := make([]byte, w*h*4)
	dst.ReadPixels(got)
	if !bytes.Equal(got, want) {
		t.Fatalf("drawn dst mismatch: got %v want %v", got[:4], want[:4])
	}

	// End MainInFrame's open frame so the app is completely idle between frames.
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame restore: %v", err)
		}
	}()
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Now Deallocate while completely idle — submit NO more frames and do NOT call PollReleases!
	// The automatic background releaser must still drain the disposal and drop IOSurfaceIsInUse to false.
	img.Deallocate()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !rootIOSurfaceInUse(surf) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("IOSurfaceIsInUse stayed true when onRelease == nil in an idle app")
}

func TestExternalIOSurfaceMalformedRejectedWithoutAbort(t *testing.T) {
	requireIOSurfaceSupport(t)
	loadTestIOSurfaceFns(t)

	var called atomic.Bool
	cb := func() { called.Store(true) }

	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: 0}, cb); err == nil {
		t.Error("Surface=0 succeeded, want error")
	}
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: testIOSurfaceFns.kSRGB}, cb); err == nil {
		t.Error("CFStringRef succeeded, want error")
	}
	badBPE := makeRootTestIOSurface(t, 64, 64, testIOSurfaceBGRA, 1)
	if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: badBPE}, cb); err == nil {
		t.Error("BytesPerElement=1 succeeded, want error")
	}
	if rootIOSurfaceInUse(badBPE) {
		t.Error("rejected malformed IOSurface left in use")
	}
	if called.Load() {
		t.Fatal("onRelease must not be called on failed import")
	}
}
