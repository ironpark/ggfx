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
	"fmt"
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

const (
	testIOSurfaceNV12Limited uint32 = 0x34323076 // '420v'
	testIOSurfaceNV12Full    uint32 = 0x34323066 // '420f'
)

// testNV12Fns is what the tests of NV12 surfaces call in IOSurface and Core Foundation besides
// testIOSurfaceFns.
var testNV12Fns struct {
	once sync.Once
	err  error

	baseAddressOfPlane, bytesPerRowOfPlane, setValue             uintptr
	arrayCreate, arrayCallBacks, stringCreate                    uintptr
	kPlaneInfo, kPlaneWidth, kPlaneHeight, kPlaneBytesPerElement uintptr
	kPlaneBytesPerRow, kPlaneOffset, kPlaneSize, kAllocSize      uintptr
	// kYCbCrMatrix is 0 on a macOS that does not export the key.
	kYCbCrMatrix uintptr
}

func loadTestNV12Fns(t *testing.T) {
	t.Helper()
	loadTestIOSurfaceFns(t)
	f := &testNV12Fns
	f.once.Do(func() {
		libs := map[string]uintptr{}
		for _, name := range []string{"IOSurface", "CoreFoundation"} {
			lib, err := purego.Dlopen("/System/Library/Frameworks/"+name+".framework/"+name, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
			if err != nil {
				f.err = err
				return
			}
			libs[name] = lib
		}
		sym := func(fw, name string) uintptr {
			p, err := purego.Dlsym(libs[fw], name)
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
		f.baseAddressOfPlane = sym("IOSurface", "IOSurfaceGetBaseAddressOfPlane")
		f.bytesPerRowOfPlane = sym("IOSurface", "IOSurfaceGetBytesPerRowOfPlane")
		f.setValue = sym("IOSurface", "IOSurfaceSetValue")
		f.kPlaneInfo = symConst("IOSurface", "kIOSurfacePlaneInfo")
		f.kPlaneWidth = symConst("IOSurface", "kIOSurfacePlaneWidth")
		f.kPlaneHeight = symConst("IOSurface", "kIOSurfacePlaneHeight")
		f.kPlaneBytesPerElement = symConst("IOSurface", "kIOSurfacePlaneBytesPerElement")
		f.kPlaneBytesPerRow = symConst("IOSurface", "kIOSurfacePlaneBytesPerRow")
		f.kPlaneOffset = symConst("IOSurface", "kIOSurfacePlaneOffset")
		f.kPlaneSize = symConst("IOSurface", "kIOSurfacePlaneSize")
		f.kAllocSize = symConst("IOSurface", "kIOSurfaceAllocSize")
		f.arrayCreate = sym("CoreFoundation", "CFArrayCreate")
		// The callbacks are a struct, passed by its address.
		f.arrayCallBacks = sym("CoreFoundation", "kCFTypeArrayCallBacks")
		f.stringCreate = sym("CoreFoundation", "CFStringCreateWithCString")
		if p, err := purego.Dlsym(libs["IOSurface"], "kIOSurfaceYCbCrMatrix"); err == nil && p != 0 {
			f.kYCbCrMatrix = **(**uintptr)(unsafe.Pointer(&p))
		}
	})
	if f.err != nil {
		t.Fatalf("load IOSurface frameworks for NV12: %v", f.err)
	}
}

// requireNV12IOSurfaceSupport skips the test unless the active driver imports NV12 surfaces.
func requireNV12IOSurfaceSupport(t *testing.T) host.IOSurfaceInfo {
	t.Helper()
	info := requireIOSurfaceSupport(t)
	if !slices.Contains(info.PixelFormats, testIOSurfaceNV12Limited) || !slices.Contains(info.PixelFormats, testIOSurfaceNV12Full) {
		t.Skipf("active driver (%s) does not advertise NV12 IOSurface import: %#x", host.CurrentDriver().Library, info.PixelFormats)
	}
	loadTestNV12Fns(t)
	return info
}

// makeRootNV12IOSurface makes a w x h NV12 surface of pixel format pf laid out as a decoder
// lays one out: a chroma plane of half the size, rounded up, and rows padded to 64 bytes. With
// floorChroma the chroma plane is half the size rounded down instead, which no import takes.
// It returns 0 if IOSurface refuses the layout.
func makeRootNV12IOSurface(t *testing.T, w, h int, pf uint32, floorChroma bool) uintptr {
	t.Helper()
	loadTestNV12Fns(t)
	f := &testIOSurfaceFns
	n := &testNV12Fns
	const cfNumberSInt32Type = 3
	num := func(v int) uintptr {
		i := int32(v)
		r, _, _ := purego.SyscallN(f.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&i)))
		return r
	}
	newDict := func(kvs [][2]uintptr) uintptr {
		d, _, _ := purego.SyscallN(f.dictCreate, 0, 0, f.keyCallbacks, f.valueCallbacks)
		for _, kv := range kvs {
			purego.SyscallN(f.dictSet, d, kv[0], kv[1])
			purego.SyscallN(f.cfRelease, kv[1])
		}
		return d
	}

	uvW, uvH := (w+1)/2, (h+1)/2
	if floorChroma {
		uvW, uvH = w/2, h/2
	}
	yBPR := (w + 63) &^ 63
	uvBPR := (uvW*2 + 63) &^ 63
	ySize, uvSize := yBPR*h, uvBPR*uvH
	planes := [2]uintptr{
		newDict([][2]uintptr{
			{n.kPlaneWidth, num(w)}, {n.kPlaneHeight, num(h)}, {n.kPlaneBytesPerElement, num(1)},
			{n.kPlaneBytesPerRow, num(yBPR)}, {n.kPlaneOffset, num(0)}, {n.kPlaneSize, num(ySize)},
		}),
		newDict([][2]uintptr{
			{n.kPlaneWidth, num(uvW)}, {n.kPlaneHeight, num(uvH)}, {n.kPlaneBytesPerElement, num(2)},
			{n.kPlaneBytesPerRow, num(uvBPR)}, {n.kPlaneOffset, num(ySize)}, {n.kPlaneSize, num(uvSize)},
		}),
	}
	defer purego.SyscallN(f.cfRelease, planes[0])
	defer purego.SyscallN(f.cfRelease, planes[1])
	arr, _, _ := purego.SyscallN(n.arrayCreate, 0, uintptr(unsafe.Pointer(&planes[0])), 2, n.arrayCallBacks)
	defer purego.SyscallN(f.cfRelease, arr)

	dict := newDict([][2]uintptr{
		{f.kWidth, num(w)},
		{f.kHeight, num(h)},
		{f.kPixelFormat, num(int(int32(pf)))},
		{n.kAllocSize, num(ySize + uvSize)},
	})
	defer purego.SyscallN(f.cfRelease, dict)
	purego.SyscallN(f.dictSet, dict, n.kPlaneInfo, arr)

	surf, _, _ := purego.SyscallN(f.create, dict)
	if surf != 0 {
		t.Cleanup(func() {
			purego.SyscallN(f.cfRelease, surf)
		})
	}
	return surf
}

// setRootIOSurfaceYCbCrMatrix names the matrix of surf as a CVPixelBuffer's attachment does:
// "ITU_R_601_4", "ITU_R_709_2" or "ITU_R_2020". It reports whether this macOS has the key.
func setRootIOSurfaceYCbCrMatrix(t *testing.T, surf uintptr, name string) bool {
	t.Helper()
	n := &testNV12Fns
	if n.kYCbCrMatrix == 0 {
		return false
	}
	const kCFStringEncodingUTF8 = 0x08000100
	cstr := append([]byte(name), 0)
	str, _, _ := purego.SyscallN(n.stringCreate, 0, uintptr(unsafe.Pointer(&cstr[0])), kCFStringEncodingUTF8)
	if str == 0 {
		t.Fatalf("CFStringCreateWithCString(%q) returned 0", name)
	}
	defer purego.SyscallN(testIOSurfaceFns.cfRelease, str)
	purego.SyscallN(n.setValue, surf, n.kYCbCrMatrix, str)
	return true
}

// nv12TestFrame is the samples of an NV12 surface: w x h of Y, and (w+1)/2 x (h+1)/2 pairs of
// Cb and Cr.
type nv12TestFrame struct {
	w, h     int
	uvW, uvH int
	y        []byte
	cbcr     []byte
}

func newNV12TestFrame(w, h int) *nv12TestFrame {
	uvW, uvH := (w+1)/2, (h+1)/2
	return &nv12TestFrame{w: w, h: h, uvW: uvW, uvH: uvH, y: make([]byte, w*h), cbcr: make([]byte, uvW*uvH*2)}
}

// newNV12PatternFrame returns a frame whose every sample differs from its neighbors', within
// what a limited range holds, so that it is a valid frame of either range.
func newNV12PatternFrame(w, h int) *nv12TestFrame {
	f := newNV12TestFrame(w, h)
	for y := range h {
		for x := range w {
			f.y[y*w+x] = byte(16 + (x*37+y*59)%220)
		}
	}
	for y := range f.uvH {
		for x := range f.uvW {
			f.cbcr[(y*f.uvW+x)*2] = byte(16 + (x*71+y*43+30)%225)
			f.cbcr[(y*f.uvW+x)*2+1] = byte(240 - (x*53+y*97+110)%225)
		}
	}
	return f
}

// fillRows sets the luma rows [y0, y1) and the chroma under them to one color.
func (f *nv12TestFrame) fillRows(y0, y1 int, y, cb, cr byte) {
	for row := y0; row < y1; row++ {
		for x := range f.w {
			f.y[row*f.w+x] = y
		}
	}
	for row := y0 / 2; row < (y1+1)/2; row++ {
		for x := range f.uvW {
			f.cbcr[(row*f.uvW+x)*2] = cb
			f.cbcr[(row*f.uvW+x)*2+1] = cr
		}
	}
}

// writeTo writes the frame into surf, and 0xEE into the padding of its rows, which nothing may show.
func (f *nv12TestFrame) writeTo(t *testing.T, surf uintptr) {
	t.Helper()
	fns := &testIOSurfaceFns
	if r, _, _ := purego.SyscallN(fns.lock, surf, 0, 0); int32(r) != 0 {
		t.Fatalf("IOSurfaceLock failed: %d", int32(r))
	}
	defer purego.SyscallN(fns.unlock, surf, 0, 0)

	plane := func(index uintptr, rowBytes, rows int, src []byte) {
		base, _, _ := purego.SyscallN(testNV12Fns.baseAddressOfPlane, surf, index)
		bpr, _, _ := purego.SyscallN(testNV12Fns.bytesPerRowOfPlane, surf, index)
		if base == 0 || int(bpr) < rowBytes {
			t.Fatalf("invalid mapping of plane %d: base=%x bytesPerRow=%d", index, base, bpr)
		}
		mem := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), int(bpr)*rows)
		for i := range mem {
			mem[i] = 0xEE
		}
		for y := range rows {
			copy(mem[y*int(bpr):], src[y*rowBytes:(y+1)*rowBytes])
		}
	}
	plane(0, f.w, f.h, f.y)
	plane(1, f.uvW*2, f.uvH, f.cbcr)
}

// nv12RefRGB converts the samples (y, cb, cr), as bytes, to RGB bytes with the equations of the
// ITU-R recommendations themselves, apart from the driver's: E'R = E'Y + 2(1-Kr)E'Cr and so on,
// from the samples scaled as the range says.
func nv12RefRGB(m ggfx.YUVMatrix, full bool, y, cb, cr float64) [3]float64 {
	var kr, kb float64
	switch m {
	case ggfx.YUVMatrixBT601:
		kr, kb = 0.299, 0.114
	case ggfx.YUVMatrixBT2020:
		kr, kb = 0.2627, 0.0593
	default:
		kr, kb = 0.2126, 0.0722
	}
	kg := 1 - kr - kb
	var ey, epb, epr float64
	if full {
		ey, epb, epr = y/255, (cb-128)/255, (cr-128)/255
	} else {
		ey, epb, epr = (y-16)/219, (cb-128)/224, (cr-128)/224
	}
	r := ey + 2*(1-kr)*epr
	b := ey + 2*(1-kb)*epb
	g := (ey - kr*r - kb*b) / kg
	clamp := func(v float64) float64 { return min(max(v, 0), 1) * 255 }
	return [3]float64{clamp(r), clamp(g), clamp(b)}
}

// refAt returns the color of the luma pixel (x, y) of f, which takes the chroma texel it lies on.
func (f *nv12TestFrame) refAt(m ggfx.YUVMatrix, full bool, x, y int) [3]float64 {
	c := ((y/2)*f.uvW + x/2) * 2
	return nv12RefRGB(m, full, float64(f.y[y*f.w+x]), float64(f.cbcr[c]), float64(f.cbcr[c+1]))
}

// nv12Tolerance is how far a channel may be from its reference: 2/255.
const nv12Tolerance = 2.0

func nearRGBA(got []byte, want [3]float64, wantA float64, tol float64) bool {
	for k := range 3 {
		if d := float64(got[k]) - want[k]; d < -tol-0.5 || d > tol+0.5 {
			return false
		}
	}
	d := float64(got[3]) - wantA
	return d >= -tol-0.5 && d <= tol+0.5
}

// checkNV12Pixels compares pix, RGBA8 pixels of a dw x dh image, with want at every pixel.
func checkNV12Pixels(t *testing.T, label string, pix []byte, dw, dh int, want func(x, y int) ([3]float64, float64)) {
	t.Helper()
	bad := 0
	for y := range dh {
		for x := range dw {
			o := (y*dw + x) * 4
			rgb, a := want(x, y)
			if nearRGBA(pix[o:o+4], rgb, a, nv12Tolerance) {
				continue
			}
			if bad < 6 {
				t.Errorf("%s: pixel (%d, %d) = %v, want (%.1f, %.1f, %.1f, %.0f) within %v", label, x, y, pix[o:o+4], rgb[0], rgb[1], rgb[2], a, nv12Tolerance)
			}
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("%s: %d of %d pixels are off", label, bad, dw*dh)
	}
}

// endFrameAndFlush ends the frame the tests run in and flushes it, so that what was deallocated
// is disposed of, and begins the frame again when the test ends.
func endFrameAndFlush(t *testing.T) {
	t.Helper()
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	t.Cleanup(func() {
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame restore: %v", err)
		}
	})
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func TestExternalIOSurfaceNV12QueryInfo(t *testing.T) {
	info := requireNV12IOSurfaceSupport(t)
	for _, pf := range []uint32{testIOSurfaceBGRA, testIOSurfaceRGBA, testIOSurfaceNV12Limited, testIOSurfaceNV12Full} {
		if !slices.Contains(info.PixelFormats, pf) {
			t.Errorf("PixelFormats %#x missing %#x", info.PixelFormats, pf)
		}
	}
}

// TestExternalIOSurfaceNV12MatricesRangesAndSizes imports real '420v' and '420f' surfaces of even
// and odd sizes, with the matrix named by the surface, by the caller, or by neither, and checks
// every pixel the image gives, read and drawn, against the ITU-R equations.
func TestExternalIOSurfaceNV12MatricesRangesAndSizes(t *testing.T) {
	requireNV12IOSurfaceSupport(t)

	// The matrices and the ranges give colors far enough apart for a wrong one to be told.
	probe := newNV12PatternFrame(17, 9)
	apart := func(a, b [3]float64) bool {
		for k := range 3 {
			if d := a[k] - b[k]; d > 3*nv12Tolerance || d < -3*nv12Tolerance {
				return true
			}
		}
		return false
	}
	for _, pair := range [][2]ggfx.YUVMatrix{{ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT709}, {ggfx.YUVMatrixBT709, ggfx.YUVMatrixBT2020}, {ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT2020}} {
		n := 0
		for y := range probe.h {
			for x := range probe.w {
				if apart(probe.refAt(pair[0], false, x, y), probe.refAt(pair[1], false, x, y)) {
					n++
				}
			}
		}
		if n < probe.w*probe.h/4 {
			t.Fatalf("the test frame tells matrices %d and %d apart at %d pixels only", pair[0], pair[1], n)
		}
	}

	type matrixCase struct {
		name     string
		metadata string // the surface's "IOSurfaceYCbCrMatrix", or "" for none
		request  ggfx.YUVMatrix
		want     ggfx.YUVMatrix
	}
	matrixCases := []matrixCase{
		{"none_default", "", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT709},
		{"metadata601", "ITU_R_601_4", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT601},
		{"metadata709", "ITU_R_709_2", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT709},
		{"metadata2020", "ITU_R_2020", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT2020},
		{"unknown_metadata", "SMPTE_240M_1995", ggfx.YUVMatrixDefault, ggfx.YUVMatrixBT709},
		{"explicit601", "", ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT601},
		{"explicit709", "", ggfx.YUVMatrixBT709, ggfx.YUVMatrixBT709},
		{"explicit2020", "", ggfx.YUVMatrixBT2020, ggfx.YUVMatrixBT2020},
		{"explicit601_over_metadata2020", "ITU_R_2020", ggfx.YUVMatrixBT601, ggfx.YUVMatrixBT601},
		{"explicit2020_over_metadata601", "ITU_R_601_4", ggfx.YUVMatrixBT2020, ggfx.YUVMatrixBT2020},
		{"explicit709_over_metadata601", "ITU_R_601_4", ggfx.YUVMatrixBT709, ggfx.YUVMatrixBT709},
	}
	type rangeCase struct {
		name     string
		pf       uint32
		request  ggfx.YUVRange
		wantFull bool
	}
	rangeCases := []rangeCase{
		{"420v", testIOSurfaceNV12Limited, ggfx.YUVRangeDefault, false},
		{"420f", testIOSurfaceNV12Full, ggfx.YUVRangeDefault, true},
		{"420v_as_full", testIOSurfaceNV12Limited, ggfx.YUVRangeFull, true},
		{"420f_as_limited", testIOSurfaceNV12Full, ggfx.YUVRangeLimited, false},
	}
	sizes := []struct{ w, h int }{{1, 1}, {2, 2}, {5, 3}, {17, 9}}

	for _, rc := range rangeCases {
		for _, mc := range matrixCases {
			for _, sz := range sizes {
				t.Run(fmt.Sprintf("%s/%s/%dx%d", rc.name, mc.name, sz.w, sz.h), func(t *testing.T) {
					w, h := sz.w, sz.h
					surf := makeRootNV12IOSurface(t, w, h, rc.pf, false)
					if surf == 0 {
						t.Fatalf("IOSurfaceCreate(%dx%d NV12) returned 0", w, h)
					}
					frame := newNV12PatternFrame(w, h)
					frame.writeTo(t, surf)
					if mc.metadata != "" && !setRootIOSurfaceYCbCrMatrix(t, surf, mc.metadata) {
						t.Skip("kIOSurfaceYCbCrMatrix is not exported by this macOS")
					}

					// Opaque says nothing of a surface without alpha.
					img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{
						Surface:   surf,
						Opaque:    w%2 == 1,
						YUVMatrix: mc.request,
						YUVRange:  rc.request,
					}, nil)
					if err != nil {
						t.Fatalf("NewExternalIOSurfaceImage: %v", err)
					}
					defer img.Deallocate()
					if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
						t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
					}
					if !rootIOSurfaceInUse(surf) {
						t.Fatal("IOSurfaceIsInUse = false immediately after import")
					}
					want := func(x, y int) ([3]float64, float64) {
						return frame.refAt(mc.want, rc.wantFull, x, y), 255
					}

					pix := make([]byte, w*h*4)
					img.ReadPixels(pix)
					checkNV12Pixels(t, "ReadPixels", pix, w, h, want)

					for _, p := range []image.Point{{0, 0}, {w - 1, h - 1}, {w / 2, h / 2}, {w - 1, 0}, {0, h - 1}} {
						rgb, _ := want(p.X, p.Y)
						c := img.At(p.X, p.Y).(color.RGBA)
						if !nearRGBA([]byte{c.R, c.G, c.B, c.A}, rgb, 255, nv12Tolerance) {
							t.Errorf("At(%d, %d) = %v, want (%.1f, %.1f, %.1f, 255)", p.X, p.Y, c, rgb[0], rgb[1], rgb[2])
						}
						c64 := img.RGBA64At(p.X, p.Y)
						if c64.A != 0xffff || !nearRGBA([]byte{byte(c64.R >> 8), byte(c64.G >> 8), byte(c64.B >> 8), byte(c64.A >> 8)}, rgb, 255, nv12Tolerance) {
							t.Errorf("RGBA64At(%d, %d) = %v, want (%.1f, %.1f, %.1f, 255)", p.X, p.Y, c64, rgb[0], rgb[1], rgb[2])
						}
						if c64.R>>8 != c64.R&0xff || c64.G>>8 != c64.G&0xff || c64.B>>8 != c64.B&0xff {
							t.Errorf("RGBA64At(%d, %d) = %v is not a byte color widened", p.X, p.Y, c64)
						}
					}
					// Outside the image there is nothing.
					if c := img.At(-1, 0).(color.RGBA); c != (color.RGBA{}) {
						t.Errorf("At(-1, 0) = %v, want zero", c)
					}
					if c := img.At(w, h).(color.RGBA); c != (color.RGBA{}) {
						t.Errorf("At(%d, %d) = %v, want zero", w, h, c)
					}

					// Drawn at its size with each filter, the image is what it reads as.
					for _, filter := range []ggfx.Filter{ggfx.FilterNearest, ggfx.FilterLinear, ggfx.FilterPixelated} {
						dst := ggfx.NewImage(w, h)
						dst.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: filter})
						dst.ReadPixels(pix)
						dst.Deallocate()
						checkNV12Pixels(t, fmt.Sprintf("DrawImage(filter %d)", filter), pix, w, h, want)
					}
				})
			}
		}
	}
}

// TestExternalIOSurfaceNV12PaddedFrameSubImageNoBleed imports a 1920x1088 surface, as a decoder
// gives for a 1920x1080 picture, whose 8 rows of padding hold another color than the picture's
// last rows, and checks that nothing of the padding shows through SubImage(0, 0, 1920, 1080),
// drawn with the linear filter at a scale that puts fragments across the picture's last row.
func TestExternalIOSurfaceNV12PaddedFrameSubImageNoBleed(t *testing.T) {
	requireNV12IOSurfaceSupport(t)
	const (
		w, h     = 1920, 1088
		pictureH = 1080
		flatY0   = 1072 // the picture's last rows are of one color from here on
	)
	// The picture's last rows and the padding differ in every sample.
	const (
		picY, picCb, picCr = 120, 100, 160
		padY, padCb, padCr = 235, 240, 16
	)

	for _, fc := range []struct {
		name string
		pf   uint32
		full bool
	}{
		{"420v", testIOSurfaceNV12Limited, false},
		{"420f", testIOSurfaceNV12Full, true},
	} {
		t.Run(fc.name, func(t *testing.T) {
			surf := makeRootNV12IOSurface(t, w, h, fc.pf, false)
			if surf == 0 {
				t.Fatal("IOSurfaceCreate(1920x1088 NV12) returned 0")
			}
			frame := newNV12PatternFrame(w, h)
			frame.fillRows(flatY0, pictureH, picY, picCb, picCr)
			frame.fillRows(pictureH, h, padY, padCb, padCr)
			frame.writeTo(t, surf)

			img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: surf, YUVMatrix: ggfx.YUVMatrixBT709}, nil)
			if err != nil {
				t.Fatalf("NewExternalIOSurfaceImage: %v", err)
			}
			defer img.Deallocate()
			if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
				t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
			}
			sub := img.SubImage(image.Rect(0, 0, w, pictureH)).(*ggfx.Image)
			if got := sub.Bounds(); got != image.Rect(0, 0, w, pictureH) {
				t.Fatalf("sub-image Bounds() = %v, want %v", got, image.Rect(0, 0, w, pictureH))
			}

			pic := nv12RefRGB(ggfx.YUVMatrixBT709, fc.full, picY, picCb, picCr)
			pad := nv12RefRGB(ggfx.YUVMatrixBT709, fc.full, padY, padCb, padCr)
			apart := 0.0
			for k := range 3 {
				apart = max(apart, pic[k]-pad[k], pad[k]-pic[k])
			}
			if apart < 60 {
				t.Fatalf("the picture's color %v and the padding's %v are too alike to tell a bleed", pic, pad)
			}

			// The sub-image reads as the picture, to its last row.
			subPix := make([]byte, w*pictureH*4)
			sub.ReadPixels(subPix)
			checkNV12Pixels(t, "sub-image ReadPixels", subPix, w, pictureH, func(x, y int) ([3]float64, float64) {
				return frame.refAt(ggfx.YUVMatrixBT709, fc.full, x, y), 255
			})
			c := sub.At(w-1, pictureH-1).(color.RGBA)
			if !nearRGBA([]byte{c.R, c.G, c.B, c.A}, pic, 255, nv12Tolerance) {
				t.Errorf("sub-image At(last pixel) = %v, want the picture's %v", c, pic)
			}
			if c := sub.At(0, pictureH).(color.RGBA); c != (color.RGBA{}) {
				t.Errorf("sub-image At(0, %d) = %v, want zero: the padding is outside it", pictureH, c)
			}

			// Scaled by 1.5 down the image, the last destination rows read between the centers of
			// the rows around the picture's edge: 1619 maps to 1079.67, a sixth into row 1080.
			const (
				scaleX, scaleY = 0.25, 1.5
				dw             = w / 4
				subDH          = pictureH * 3 / 2
				fullDH         = h * 3 / 2
				firstFlatRow   = flatY0*3/2 + 2 // the first row that reads the flat rows alone
			)
			draw := func(src *ggfx.Image, dh int, filter ggfx.Filter) []byte {
				dst := ggfx.NewImage(dw, dh)
				defer dst.Deallocate()
				op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: filter}
				op.GeoM.Scale(scaleX, scaleY)
				dst.DrawImage(src, op)
				pix := make([]byte, dw*dh*4)
				dst.ReadPixels(pix)
				return pix
			}
			rowsAre := func(label string, pix []byte, y0, y1 int, want [3]float64) {
				t.Helper()
				for y := y0; y < y1; y++ {
					for x := range dw {
						o := (y*dw + x) * 4
						if !nearRGBA(pix[o:o+4], want, 255, nv12Tolerance) {
							t.Fatalf("%s: pixel (%d, %d) = %v, want (%.1f, %.1f, %.1f, 255) within %v", label, x, y, pix[o:o+4], want[0], want[1], want[2], nv12Tolerance)
						}
					}
				}
			}

			for _, filter := range []ggfx.Filter{ggfx.FilterLinear, ggfx.FilterNearest, ggfx.FilterPixelated} {
				pix := draw(sub, subDH, filter)
				rowsAre(fmt.Sprintf("sub-image, filter %d", filter), pix, firstFlatRow, subDH, pic)
			}

			// The whole surface drawn the same way does show the padding in those rows: the check
			// above would see a bleed if there were one.
			pix := draw(img, fullDH, ggfx.FilterLinear)
			o := ((subDH-1)*dw + dw/2) * 4
			if nearRGBA(pix[o:o+4], pic, 255, 2*nv12Tolerance) {
				t.Fatalf("the whole surface's row %d = %v is the picture's color: the padding is not where the test puts it", subDH-1, pix[o:o+4])
			}
			rowsAre("whole surface padding", pix, subDH+3, fullDH, pad)

			// Drawn with triangles from the sub-image, with each address mode that reads inside it.
			for _, address := range []ggfx.Address{ggfx.AddressUnsafe, ggfx.AddressClampToZero} {
				dst := ggfx.NewImage(dw, subDH)
				vs := []ggfx.Vertex{
					{DstX: 0, DstY: 0, SrcX: 0, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: dw, DstY: 0, SrcX: w, SrcY: 0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: 0, DstY: subDH, SrcX: 0, SrcY: pictureH, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
					{DstX: dw, DstY: subDH, SrcX: w, SrcY: pictureH, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
				}
				dst.DrawTriangles(vs, []uint16{0, 1, 2, 1, 2, 3}, sub, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear, Address: address})
				tri := make([]byte, dw*subDH*4)
				dst.ReadPixels(tri)
				dst.Deallocate()
				// With AddressClampToZero the very last row fades out, at the picture's color: the
				// rows before it are whole.
				rowsAre(fmt.Sprintf("DrawTriangles, address %d", address), tri, firstFlatRow, subDH-1, pic)
				last := tri[((subDH-1)*dw+dw/2)*4:][:4]
				if a := float64(last[3]); a < 128 {
					t.Errorf("DrawTriangles, address %d: last row alpha = %v, want most of a pixel", address, a)
				} else {
					unpremultiplied := [3]float64{pic[0] * a / 255, pic[1] * a / 255, pic[2] * a / 255}
					if !nearRGBA(last, unpremultiplied, a, nv12Tolerance) {
						t.Errorf("DrawTriangles, address %d: last row = %v, want the picture's color %v at alpha %v", address, last, pic, a)
					}
				}
			}
		})
	}
}

// TestExternalIOSurfaceNV12DrawImagesAndTriangles draws NV12 images with DrawImages and with
// DrawTriangles in each address mode, on surfaces of odd sizes.
func TestExternalIOSurfaceNV12DrawImagesAndTriangles(t *testing.T) {
	requireNV12IOSurfaceSupport(t)

	importFrame := func(t *testing.T, frame *nv12TestFrame, pf uint32, m ggfx.YUVMatrix) *ggfx.Image {
		t.Helper()
		surf := makeRootNV12IOSurface(t, frame.w, frame.h, pf, false)
		if surf == 0 {
			t.Fatalf("IOSurfaceCreate(%dx%d NV12) returned 0", frame.w, frame.h)
		}
		frame.writeTo(t, surf)
		img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: surf, YUVMatrix: m}, nil)
		if err != nil {
			t.Fatalf("NewExternalIOSurfaceImage: %v", err)
		}
		t.Cleanup(img.Deallocate)
		return img
	}
	white := func() ggfx.Vertex { return ggfx.Vertex{ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1} }
	quad := func(dx0, dy0, dx1, dy1, sx0, sy0, sx1, sy1 float32) []ggfx.Vertex {
		vs := []ggfx.Vertex{white(), white(), white(), white()}
		vs[0].DstX, vs[0].DstY, vs[0].SrcX, vs[0].SrcY = dx0, dy0, sx0, sy0
		vs[1].DstX, vs[1].DstY, vs[1].SrcX, vs[1].SrcY = dx1, dy0, sx1, sy0
		vs[2].DstX, vs[2].DstY, vs[2].SrcX, vs[2].SrcY = dx0, dy1, sx0, sy1
		vs[3].DstX, vs[3].DstY, vs[3].SrcX, vs[3].SrcY = dx1, dy1, sx1, sy1
		return vs
	}
	quadIndices := []uint16{0, 1, 2, 1, 2, 3}

	t.Run("DrawImages", func(t *testing.T) {
		const w, h = 17, 9
		frameA := newNV12PatternFrame(w, h)
		frameB := newNV12PatternFrame(5, 3)
		a := importFrame(t, frameA, testIOSurfaceNV12Limited, ggfx.YUVMatrixBT601)
		b := importFrame(t, frameB, testIOSurfaceNV12Full, ggfx.YUVMatrixBT2020)
		// An image that is not NV12 goes with them in one call.
		plain := ggfx.NewImage(4, 4)
		defer plain.Deallocate()
		plain.Fill(color.RGBA{R: 10, G: 200, B: 30, A: 255})

		const dw, dh = 48, 24
		dst := ggfx.NewImage(dw, dh)
		defer dst.Deallocate()
		draws := []ggfx.ImageDraw{
			{Image: a, X: 1, Y: 2, ColorScale: ggfx.ColorScale{}},
			{Image: plain, X: 20, Y: 14},
			{Image: b, X: 30, Y: 3},
			{Image: a, X: 26, Y: 13},
		}
		dst.DrawImages(draws, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy})
		pix := make([]byte, dw*dh*4)
		dst.ReadPixels(pix)
		checkNV12Pixels(t, "DrawImages", pix, dw, dh, func(x, y int) ([3]float64, float64) {
			// The later draws are over the earlier.
			if x >= 26 && x < 26+w && y >= 13 && y < 13+h {
				return frameA.refAt(ggfx.YUVMatrixBT601, false, x-26, y-13), 255
			}
			if x >= 30 && x < 35 && y >= 3 && y < 6 {
				return frameB.refAt(ggfx.YUVMatrixBT2020, true, x-30, y-3), 255
			}
			if x >= 20 && x < 24 && y >= 14 && y < 18 {
				return [3]float64{10, 200, 30}, 255
			}
			if x >= 1 && x < 1+w && y >= 2 && y < 2+h {
				return frameA.refAt(ggfx.YUVMatrixBT601, false, x-1, y-2), 255
			}
			return [3]float64{}, 0
		})
	})

	t.Run("DrawTriangles_Unsafe", func(t *testing.T) {
		const w, h = 17, 9
		frame := newNV12PatternFrame(w, h)
		img := importFrame(t, frame, testIOSurfaceNV12Limited, ggfx.YUVMatrixDefault)
		// Twice the size, with the nearest filter: each pixel of the image is a 2x2 block.
		dst := ggfx.NewImage(2*w, 2*h)
		defer dst.Deallocate()
		dst.DrawTriangles(quad(0, 0, 2*w, 2*h, 0, 0, w, h), quadIndices, img, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy})
		pix := make([]byte, 2*w*2*h*4)
		dst.ReadPixels(pix)
		checkNV12Pixels(t, "DrawTriangles", pix, 2*w, 2*h, func(x, y int) ([3]float64, float64) {
			return frame.refAt(ggfx.YUVMatrixBT709, false, x/2, y/2), 255
		})
	})

	// With AddressClampToZero the edge of the image fades out at its own color: a fragment half
	// outside has half the alpha and, premultiplied, half the color, with nothing of black in it.
	t.Run("DrawTriangles_ClampToZero_NoHalo", func(t *testing.T) {
		const (
			w, h   = 17, 9
			margin = 4
			dw, dh = w + 2*margin + 1, h + 2*margin + 1
		)
		const flatY, flatCb, flatCr = 180, 80, 200
		for _, fc := range []struct {
			name string
			pf   uint32
			full bool
		}{
			{"420v", testIOSurfaceNV12Limited, false},
			{"420f", testIOSurfaceNV12Full, true},
		} {
			t.Run(fc.name, func(t *testing.T) {
				frame := newNV12TestFrame(w, h)
				frame.fillRows(0, h, flatY, flatCb, flatCr)
				img := importFrame(t, frame, fc.pf, ggfx.YUVMatrixBT601)
				flat := nv12RefRGB(ggfx.YUVMatrixBT601, fc.full, flatY, flatCb, flatCr)
				if min(flat[0], flat[1], flat[2]) > 200 || max(flat[0], flat[1], flat[2]) < 100 {
					t.Fatalf("the test color %v would not show a dark fringe", flat)
				}

				// The quad reads a margin around the image, and puts the image half a pixel off the
				// destination's pixels: the fragments along its edge are half inside, and those at
				// its corners a quarter.
				const off = margin + 0.5
				vs := quad(0.5, 0.5, 0.5+w+2*margin, 0.5+h+2*margin, -margin, -margin, w+margin, h+margin)
				coverage := func(x, y int) float64 {
					axis := func(p int, n int) float64 {
						switch d := float64(p) + 0.5 - off; {
						case d >= 0.5 && d <= float64(n)-0.5:
							return 1
						case d == 0 || d == float64(n):
							return 0.5
						default:
							return 0
						}
					}
					return axis(x, w) * axis(y, h)
				}

				// Over nothing: premultiplied color and alpha.
				dst := ggfx.NewImage(dw, dh)
				defer dst.Deallocate()
				dst.DrawTriangles(vs, quadIndices, img, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear, Address: ggfx.AddressClampToZero})
				pix := make([]byte, dw*dh*4)
				dst.ReadPixels(pix)
				var whole, half, quarter int
				checkNV12Pixels(t, "over nothing", pix, dw, dh, func(x, y int) ([3]float64, float64) {
					a := coverage(x, y)
					switch a {
					case 1:
						whole++
					case 0.5:
						half++
					case 0.25:
						quarter++
					}
					return [3]float64{flat[0] * a, flat[1] * a, flat[2] * a}, 255 * a
				})
				if whole != (w-1)*(h-1) || half != 2*(w-1)+2*(h-1) || quarter != 4 {
					t.Fatalf("fragments: %d whole, %d half, %d quarter: the quad is not where the test puts it", whole, half, quarter)
				}

				// Over white, blended as usual: the edge is between the color and white, and no
				// darker than either.
				over := ggfx.NewImage(dw, dh)
				defer over.Deallocate()
				over.Fill(color.White)
				over.DrawTriangles(vs, quadIndices, img, &ggfx.DrawTrianglesOptions{Filter: ggfx.FilterLinear, Address: ggfx.AddressClampToZero})
				over.ReadPixels(pix)
				checkNV12Pixels(t, "over white", pix, dw, dh, func(x, y int) ([3]float64, float64) {
					a := coverage(x, y)
					return [3]float64{flat[0]*a + 255*(1-a), flat[1]*a + 255*(1-a), flat[2]*a + 255*(1-a)}, 255
				})

				// With the nearest filter a fragment is in or out.
				dst.Clear()
				dst.DrawTriangles(quad(0, 0, w+2*margin, h+2*margin, -margin, -margin, w+margin, h+margin), quadIndices, img, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Address: ggfx.AddressClampToZero})
				dst.ReadPixels(pix)
				checkNV12Pixels(t, "nearest", pix, dw, dh, func(x, y int) ([3]float64, float64) {
					if x >= margin && x < margin+w && y >= margin && y < margin+h {
						return flat, 255
					}
					return [3]float64{}, 0
				})
			})
		}
	})

	// With AddressRepeat the image tiles. Its period is odd, so that the chroma under a luma pixel
	// is another one in every other tile unless each tap wraps by itself.
	t.Run("DrawTriangles_Repeat", func(t *testing.T) {
		for _, sz := range []struct{ w, h int }{{5, 3}, {17, 9}, {1, 1}} {
			t.Run(fmt.Sprintf("%dx%d", sz.w, sz.h), func(t *testing.T) {
				w, h := sz.w, sz.h
				frame := newNV12PatternFrame(w, h)
				img := importFrame(t, frame, testIOSurfaceNV12Full, ggfx.YUVMatrixBT709)
				// Three tiles each way, from one before the image to one after it.
				dw, dh := 3*w, 3*h
				dst := ggfx.NewImage(dw, dh)
				defer dst.Deallocate()
				vs := quad(0, 0, float32(dw), float32(dh), float32(-w), float32(-h), float32(2*w), float32(2*h))
				dst.DrawTriangles(vs, quadIndices, img, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Address: ggfx.AddressRepeat})
				pix := make([]byte, dw*dh*4)
				dst.ReadPixels(pix)
				checkNV12Pixels(t, "repeat, nearest", pix, dw, dh, func(x, y int) ([3]float64, float64) {
					return frame.refAt(ggfx.YUVMatrixBT709, true, x%w, y%h), 255
				})
			})
		}

		// Of one color, the image tiles without a seam with the linear filter as well.
		t.Run("linear_flat", func(t *testing.T) {
			const w, h = 5, 3
			const flatY, flatCb, flatCr = 90, 200, 60
			frame := newNV12TestFrame(w, h)
			frame.fillRows(0, h, flatY, flatCb, flatCr)
			img := importFrame(t, frame, testIOSurfaceNV12Limited, ggfx.YUVMatrixBT2020)
			flat := nv12RefRGB(ggfx.YUVMatrixBT2020, false, flatY, flatCb, flatCr)
			const dw, dh = 4 * w, 4 * h
			dst := ggfx.NewImage(dw, dh)
			defer dst.Deallocate()
			// Off the pixels by a third, so that every fragment is between texels.
			vs := quad(0, 0, dw, dh, -w+1.0/3, -h+1.0/3, 3*w+1.0/3, 3*h+1.0/3)
			dst.DrawTriangles(vs, quadIndices, img, &ggfx.DrawTrianglesOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear, Address: ggfx.AddressRepeat})
			pix := make([]byte, dw*dh*4)
			dst.ReadPixels(pix)
			checkNV12Pixels(t, "repeat, linear", pix, dw, dh, func(x, y int) ([3]float64, float64) {
				return flat, 255
			})
		})
	})
}

// TestExternalIOSurfaceNV12DeallocateReleasesOnce checks that an NV12 image, which is two planes
// of one surface underneath, lets go of the surface and calls onRelease exactly once.
func TestExternalIOSurfaceNV12DeallocateReleasesOnce(t *testing.T) {
	requireNV12IOSurfaceSupport(t)
	const w, h = 17, 9

	for _, used := range []bool{true, false} {
		name := "drawn_and_read"
		if !used {
			name = "never_used"
		}
		t.Run(name, func(t *testing.T) {
			surf := makeRootNV12IOSurface(t, w, h, testIOSurfaceNV12Limited, false)
			if surf == 0 {
				t.Fatal("IOSurfaceCreate(17x9 NV12) returned 0")
			}
			frame := newNV12PatternFrame(w, h)
			frame.writeTo(t, surf)

			var count atomic.Int32
			released := make(chan struct{}, 4)
			img, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: surf}, func() {
				count.Add(1)
				released <- struct{}{}
			})
			if err != nil {
				t.Fatalf("NewExternalIOSurfaceImage: %v", err)
			}
			if !rootIOSurfaceInUse(surf) {
				t.Fatal("IOSurfaceIsInUse = false after import")
			}

			if used {
				dst := ggfx.NewImage(w, h)
				defer dst.Deallocate()
				dst.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy})
				pix := make([]byte, w*h*4)
				dst.ReadPixels(pix)
				checkNV12Pixels(t, "DrawImage", pix, w, h, func(x, y int) ([3]float64, float64) {
					return frame.refAt(ggfx.YUVMatrixBT709, false, x, y), 255
				})
				// Drawn again after the commit the read made, and read itself.
				dst.DrawImage(img, &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy, Filter: ggfx.FilterLinear})
				img.ReadPixels(pix)
				if got := count.Load(); got != 0 {
					t.Fatalf("onRelease fired %d times before Deallocate", got)
				}
			}

			img.Deallocate()
			img.Deallocate()
			endFrameAndFlush(t)

			select {
			case <-released:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for onRelease after Deallocate")
			}
			if rootIOSurfaceInUse(surf) {
				t.Fatal("IOSurfaceIsInUse = true after onRelease fired")
			}
			// The second plane brings no second release, however long it is waited for.
			for range 3 {
				if _, err := host.PollReleases(); err != nil {
					t.Fatalf("PollReleases: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if got := count.Load(); got != 1 {
				t.Fatalf("onRelease fired %d times, want 1", got)
			}
		})
	}
}

// TestExternalIOSurfaceNV12MalformedRejectedWithoutAbort imports surfaces that claim to be NV12
// and are not what an import takes: each is an error, and none aborts the process.
func TestExternalIOSurfaceNV12MalformedRejectedWithoutAbort(t *testing.T) {
	requireNV12IOSurfaceSupport(t)

	var called atomic.Bool
	cb := func() { called.Store(true) }

	for _, pf := range []uint32{testIOSurfaceNV12Limited, testIOSurfaceNV12Full} {
		// A chroma plane of half the size rounded down has no chroma for the last column and row
		// of an odd size.
		if surf := makeRootNV12IOSurface(t, 17, 9, pf, true); surf == 0 {
			t.Logf("IOSurface refuses a %#x surface with a floored chroma plane itself", pf)
		} else {
			if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: surf}, cb); err == nil {
				t.Errorf("%#x with a floored chroma plane succeeded, want error", pf)
			}
			if rootIOSurfaceInUse(surf) {
				t.Errorf("rejected %#x surface left in use", pf)
			}
		}

		// No planes at all, with the 4 bytes an element of an RGBA surface.
		noPlanes := makeRootTestIOSurface(t, 16, 16, pf, 4)
		if _, err := ggfx.NewExternalIOSurfaceImage(ggfx.IOSurfaceDesc{Surface: noPlanes}, cb); err == nil {
			t.Errorf("%#x without planes succeeded, want error", pf)
		}
		if rootIOSurfaceInUse(noPlanes) {
			t.Errorf("rejected %#x surface without planes left in use", pf)
		}

		// A matrix or a range that is none of the constants.
		good := makeRootNV12IOSurface(t, 16, 16, pf, false)
		if good == 0 {
			t.Fatal("IOSurfaceCreate(16x16 NV12) returned 0")
		}
		for _, desc := range []ggfx.IOSurfaceDesc{
			{Surface: good, YUVMatrix: ggfx.YUVMatrixBT2020 + 1},
			{Surface: good, YUVRange: ggfx.YUVRangeFull + 1},
		} {
			if _, err := ggfx.NewExternalIOSurfaceImage(desc, cb); err == nil {
				t.Errorf("YUV options (%d, %d) succeeded, want error", desc.YUVMatrix, desc.YUVRange)
			}
		}
		if rootIOSurfaceInUse(good) {
			t.Errorf("%#x surface of rejected imports left in use", pf)
		}
	}
	if called.Load() {
		t.Fatal("onRelease must not be called on failed import")
	}
}
