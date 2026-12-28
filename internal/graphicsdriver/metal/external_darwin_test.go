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

package metal

import (
	"bytes"
	"errors"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/internal/color"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/metal/mtl"
	"github.com/ironpark/ggfx/internal/shader"
)

func newClosableTestGraphics(t *testing.T) *Graphics {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	drv, err := NewGraphics(color.ColorSpaceSRGB)
	if err != nil {
		t.Skipf("no Metal device: %v", err)
	}
	g := drv.(*Graphics)
	if err := g.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() {
		if !g.closed {
			_ = g.Close()
		}
	})
	return g
}

func createTestIOSurface(t *testing.T, width, height int, pixelFormat uint32, bpe int) uintptr {
	t.Helper()
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}
	s := &ioSurface
	num := func(v int32) uintptr {
		r, _, _ := purego.SyscallN(s.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&v)))
		return r
	}
	dict, _, _ := purego.SyscallN(s.dictCreate, 0, 0, s.keyCallbacks, s.valueCallbacks)
	defer purego.SyscallN(s.cfRelease, dict)

	kvs := [][2]uintptr{
		{s.kWidth, num(int32(width))},
		{s.kHeight, num(int32(height))},
		{s.kBytesPerElement, num(int32(bpe))},
	}
	if pixelFormat != 0 {
		kvs = append(kvs, [2]uintptr{s.kPixelFormat, num(int32(pixelFormat))})
	}
	for _, kv := range kvs {
		purego.SyscallN(s.dictSet, dict, kv[0], kv[1])
		purego.SyscallN(s.cfRelease, kv[1])
	}
	surf, _, _ := purego.SyscallN(s.create, dict)
	if surf == 0 {
		t.Fatalf("IOSurfaceCreate(%dx%d, pf=0x%08x, bpe=%d) returned 0", width, height, pixelFormat, bpe)
	}
	t.Cleanup(func() {
		purego.SyscallN(s.cfRelease, surf)
	})
	return surf
}

func createPlanarNV12TestIOSurface(t *testing.T, width, height int) uintptr {
	t.Helper()
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}
	libIO, err := purego.Dlopen("/System/Library/Frameworks/IOSurface.framework/IOSurface", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatalf("dlopen IOSurface: %v", err)
	}
	libCF, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatalf("dlopen CoreFoundation: %v", err)
	}
	symConst := func(lib uintptr, name string) uintptr {
		p, err := purego.Dlsym(lib, name)
		if err != nil {
			t.Fatalf("dlsym %s: %v", name, err)
		}
		return **(**uintptr)(unsafe.Pointer(&p))
	}
	symFn := func(lib uintptr, name string) uintptr {
		p, err := purego.Dlsym(lib, name)
		if err != nil {
			t.Fatalf("dlsym %s: %v", name, err)
		}
		return p
	}

	kPlaneInfo := symConst(libIO, "kIOSurfacePlaneInfo")
	kPlaneWidth := symConst(libIO, "kIOSurfacePlaneWidth")
	kPlaneHeight := symConst(libIO, "kIOSurfacePlaneHeight")
	kPlaneBPE := symConst(libIO, "kIOSurfacePlaneBytesPerElement")
	cfArrayCreate := symFn(libCF, "CFArrayCreate")
	kCFTypeArrayCallBacks := symFn(libCF, "kCFTypeArrayCallBacks")

	s := &ioSurface
	num := func(v int32) uintptr {
		r, _, _ := purego.SyscallN(s.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&v)))
		return r
	}
	makePlane := func(pw, ph, pbpe int32) uintptr {
		d, _, _ := purego.SyscallN(s.dictCreate, 0, 0, s.keyCallbacks, s.valueCallbacks)
		for _, kv := range [][2]uintptr{
			{kPlaneWidth, num(pw)},
			{kPlaneHeight, num(ph)},
			{kPlaneBPE, num(pbpe)},
		} {
			purego.SyscallN(s.dictSet, d, kv[0], kv[1])
			purego.SyscallN(s.cfRelease, kv[1])
		}
		return d
	}
	p0 := makePlane(int32(width), int32(height), 1)
	defer purego.SyscallN(s.cfRelease, p0)
	p1 := makePlane(int32(width/2), int32(height/2), 2)
	defer purego.SyscallN(s.cfRelease, p1)
	planes := [2]uintptr{p0, p1}
	arr, _, _ := purego.SyscallN(cfArrayCreate, 0, uintptr(unsafe.Pointer(&planes[0])), 2, kCFTypeArrayCallBacks)
	defer purego.SyscallN(s.cfRelease, arr)

	const nv12 uint32 = 0x34323076 // '420v'
	dict, _, _ := purego.SyscallN(s.dictCreate, 0, 0, s.keyCallbacks, s.valueCallbacks)
	defer purego.SyscallN(s.cfRelease, dict)
	for _, kv := range [][2]uintptr{
		{s.kWidth, num(int32(width))},
		{s.kHeight, num(int32(height))},
		{s.kPixelFormat, num(int32(nv12))},
	} {
		purego.SyscallN(s.dictSet, dict, kv[0], kv[1])
		purego.SyscallN(s.cfRelease, kv[1])
	}
	purego.SyscallN(s.dictSet, dict, kPlaneInfo, arr)

	surf, _, _ := purego.SyscallN(s.create, dict)
	if surf == 0 {
		t.Skip("OS did not allocate planar NV12 test IOSurface")
	}
	t.Cleanup(func() {
		purego.SyscallN(s.cfRelease, surf)
	})
	return surf
}

func ioSurfaceInUse(surf uintptr) bool {
	r, _, _ := purego.SyscallN(ioSurface.isInUse, surf)
	return r&0xff != 0
}

// fillTestIOSurface writes deterministic asymmetric bytes into surf and returns the expected
// premultiplied RGBA8 pixels (accounting for pixelFormat and opaque). Pixel (0,0) gets raw bytes
// [17, 34, 51, 0] so BGRA vs RGBA swaps and opaque alpha forcing are unmistakably visible.
func fillTestIOSurface(t *testing.T, surf uintptr, w, h int, pixelFormat uint32, opaque bool) []byte {
	t.Helper()
	if r, _, _ := purego.SyscallN(ioSurface.lock, surf, 0, 0); int32(r) != 0 {
		t.Fatalf("IOSurfaceLock failed: %d", int32(r))
	}
	defer purego.SyscallN(ioSurface.unlock, surf, 0, 0)

	base, _, _ := purego.SyscallN(ioSurface.baseAddress, surf)
	stride, _, _ := purego.SyscallN(ioSurface.bytesPerRow, surf)
	if base == 0 || stride < uintptr(w*4) {
		t.Fatalf("invalid IOSurface lock mapping: base=%x stride=%d", base, stride)
	}
	mem := unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), int(stride)*h)
	want := make([]byte, w*h*4)
	isBGRA := pixelFormat == graphicsdriver.IOSurfacePixelFormatBGRA

	for y := range h {
		for x := range w {
			var b0, b1, b2, b3 byte
			if x == 0 && y == 0 {
				b0, b1, b2, b3 = 17, 34, 51, 0
			} else {
				b0 = byte((17 + x*7 + y*3) & 0xff)
				b1 = byte((34 + x*5 + y*11) & 0xff)
				b2 = byte((51 + x*13 + y*2) & 0xff)
				b3 = byte((x*17 + y*19) & 0xff)
				if x == w-1 && y == h-1 {
					b3 = 0 // Verify opaque forcing at bottom-right odd boundary too.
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

func compileCopySrc0Shader(t *testing.T, g *Graphics) (*shader.Program, graphicsdriver.Shader) {
	t.Helper()
	prog, err := shader.CompileUser([]byte(`
fn fragment(v: Vertex) -> vec4f {
	return src0_unsafe_at(v.src_pos);
}
`))
	if err != nil {
		t.Fatalf("shader.CompileUser: %v", err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader: %v", err)
	}
	t.Cleanup(sh.Dispose)
	return prog, sh
}

func TestExternalIOSurfaceQueryInfo(t *testing.T) {
	g := newClosableTestGraphics(t)

	info := g.QueryIOSurfaceInfo()
	if !info.Available {
		t.Fatal("QueryIOSurfaceInfo().Available = false, want true")
	}
	if !slices.Contains(info.PixelFormats, graphicsdriver.IOSurfacePixelFormatBGRA) {
		t.Errorf("PixelFormats %v missing 'BGRA'", info.PixelFormats)
	}
	if !slices.Contains(info.PixelFormats, graphicsdriver.IOSurfacePixelFormatRGBA) {
		t.Errorf("PixelFormats %v missing 'RGBA'", info.PixelFormats)
	}
	if info.SupportsOpaque != mtl.TextureSwizzleAvailable() {
		t.Errorf("SupportsOpaque = %v, want %v", info.SupportsOpaque, mtl.TextureSwizzleAvailable())
	}
	if info.SupportsSharedEvent {
		t.Error("SupportsSharedEvent = true, want false in v1")
	}
	if info.MaxImageSize != g.MaxImageSize() || info.MaxImageSize <= 0 {
		t.Errorf("MaxImageSize = %d, want %d", info.MaxImageSize, g.MaxImageSize())
	}

	// Mutating returned slice must not corrupt cached info.
	info.PixelFormats[0] = 0xDEADBEEF
	info2 := g.QueryIOSurfaceInfo()
	if info2.PixelFormats[0] != graphicsdriver.IOSurfacePixelFormatBGRA {
		t.Errorf("cached PixelFormats mutated: got 0x%08x", info2.PixelFormats[0])
	}

	// Thread-safety under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				q := g.QueryIOSurfaceInfo()
				if !q.Available || len(q.PixelFormats) != 2 {
					t.Errorf("concurrent QueryIOSurfaceInfo unexpected: %+v", q)
					return
				}
			}
		}()
	}
	wg.Wait()

	// After Close, QueryIOSurfaceInfo returns unavailable.
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	afterClose := g.QueryIOSurfaceInfo()
	if afterClose.Available {
		t.Errorf("QueryIOSurfaceInfo after Close = %+v, want Available=false", afterClose)
	}
}

func TestExternalIOSurfaceImportDrawReadbackAndOpaque(t *testing.T) {
	const w, h = 17, 9
	formats := []struct {
		name string
		pf   uint32
	}{
		{"BGRA", graphicsdriver.IOSurfacePixelFormatBGRA},
		{"RGBA", graphicsdriver.IOSurfacePixelFormatRGBA},
	}

	for _, fc := range formats {
		for _, opaque := range []bool{false, true} {
			name := fc.name
			if opaque {
				name += "_Opaque"
			} else {
				name += "_Alpha"
			}
			t.Run(name, func(t *testing.T) {
				g := newClosableTestGraphics(t)
				if opaque && !mtl.TextureSwizzleAvailable() {
					t.Skip("MTLTextureSwizzle not available")
				}

				surf := createTestIOSurface(t, w, h, fc.pf, 4)
				want := fillTestIOSurface(t, surf, w, h, fc.pf, opaque)
				if ioSurfaceInUse(surf) {
					t.Fatal("fresh IOSurface unexpectedly in use before import")
				}

				released := make(chan struct{}, 1)
				ext, gotW, gotH, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
					Surface: surf,
					Opaque:  opaque,
				}, func() {
					released <- struct{}{}
				})
				if err != nil {
					t.Fatalf("NewExternalIOSurfaceImage: %v", err)
				}
				if gotW != w || gotH != h {
					t.Fatalf("authoritative dims = %dx%d, want %dx%d", gotW, gotH, w, h)
				}
				if !ioSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = false after import, want true")
				}

				// 1. Direct ReadPixels on external image: unified-memory render-pass AND forced blit path.
				for _, forceBlit := range []bool{false, true} {
					g.forceBlitReadbackForTest = forceBlit
					mode := "renderpass"
					if forceBlit {
						mode = "blit"
					}
					if err := g.Begin(); err != nil {
						t.Fatalf("Begin(%s): %v", mode, err)
					}
					full := make([]byte, w*h*4)
					one := make([]byte, 4)
					sub := make([]byte, 3*5*4)
					err := ext.ReadPixels([]graphicsdriver.PixelsArgs{
						{Pixels: full, Region: image.Rect(0, 0, w, h)},
						{Pixels: one, Region: image.Rect(w-1, h-1, w, h)},
						{Pixels: sub, Region: image.Rect(5, 2, 8, 7)},
					})
					if err != nil {
						t.Fatalf("ReadPixels(%s): %v", mode, err)
					}
					if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
						t.Fatalf("End(%s): %v", mode, err)
					}
					if !bytes.Equal(full, want) {
						t.Fatalf("ReadPixels(%s) full mismatch at (0,0): got %v want %v", mode, full[:4], want[:4])
					}
					brOff := ((h-1)*w + (w - 1)) * 4
					if !bytes.Equal(one, want[brOff:brOff+4]) {
						t.Fatalf("ReadPixels(%s) bottom-right (16,8): got %v want %v", mode, one, want[brOff:brOff+4])
					}
					for y := range 5 {
						sOff := ((2+y)*w + 5) * 4
						dOff := y * 3 * 4
						if !bytes.Equal(sub[dOff:dOff+12], want[sOff:sOff+12]) {
							t.Fatalf("ReadPixels(%s) subrow %d: got %v want %v", mode, y, sub[dOff:dOff+12], want[sOff:sOff+12])
						}
					}
				}
				g.forceBlitReadbackForTest = false

				// 2. Sampling via DrawTriangles and DrawQuads into an offscreen RGBA8 destination.
				prog, sh := compileCopySrc0Shader(t, g)
				dstTri, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatalf("NewImage dstTri: %v", err)
				}
				defer dstTri.Dispose()
				dstQuad, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatalf("NewImage dstQuad: %v", err)
				}
				defer dstQuad.Dispose()

				if err := g.Begin(); err != nil {
					t.Fatalf("Begin draw: %v", err)
				}
				vs, is := fullQuadVertices(w, h)
				if err := g.SetVertices(vs, is); err != nil {
					t.Fatalf("SetVertices: %v", err)
				}
				u := makeInternalUniforms(prog, w, h)
				var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
				srcs[0] = ext
				if err := g.DrawTriangles(dstTri, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
					t.Fatalf("DrawTriangles: %v", err)
				}
				if err := g.SetQuadInstances([]graphics.QuadInstance{{
					DstX0: 0, DstY0: 0, DstX1: w, DstY1: h,
					SrcX0: 0, SrcY0: 0, SrcX1: w, SrcY1: h,
					ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1,
				}}); err != nil {
					t.Fatalf("SetQuadInstances: %v", err)
				}
				if err := g.DrawQuads(dstQuad, srcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, w, h), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, u, graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
					t.Fatalf("DrawQuads: %v", err)
				}
				gotTri := readAll(t, dstTri, w, h, 4)
				gotQuad := readAll(t, dstQuad, w, h, 4)
				ext.Dispose()
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatalf("End draw: %v", err)
				}

				if !bytes.Equal(gotTri, want) {
					t.Fatalf("DrawTriangles mismatch at (0,0): got %v want %v", gotTri[:4], want[:4])
				}
				if !bytes.Equal(gotQuad, want) {
					t.Fatalf("DrawQuads mismatch at (0,0): got %v want %v", gotQuad[:4], want[:4])
				}

				// Poll until retired.
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if err := g.PollExternalReleases(); err != nil {
						t.Fatalf("PollExternalReleases: %v", err)
					}
					select {
					case <-released:
						if ioSurfaceInUse(surf) {
							t.Fatal("IOSurfaceIsInUse = true after onRelease fired")
						}
						return
					default:
						time.Sleep(2 * time.Millisecond)
					}
				}
				t.Fatal("timed out waiting for onRelease after draw + Dispose")
			})
		}
	}
}

func TestExternalIOSurfaceReadOnlyGuards(t *testing.T) {
	g := newClosableTestGraphics(t)
	const w, h = 17, 9
	surf := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
	ext, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, nil)
	if err != nil {
		t.Fatalf("NewExternalIOSurfaceImage: %v", err)
	}
	defer ext.Dispose()

	prog, sh := compileCopySrc0Shader(t, g)
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	defer g.End(graphicsdriver.FlushModeEndFrame)

	if err := ext.WritePixels([]graphicsdriver.PixelsArgs{{
		Pixels: make([]byte, w*h*4),
		Region: image.Rect(0, 0, w, h),
	}}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("WritePixels on external image = %v, want ErrInvalidArgument", err)
	}

	vs, is := fullQuadVertices(w, h)
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	u := makeInternalUniforms(prog, w, h)
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	if err := g.DrawTriangles(ext, noSrcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("DrawTriangles(dst=ext) = %v, want ErrInvalidArgument", err)
	}
	// Even a 0-index draw targeting an external image must be refused.
	if err := g.DrawTriangles(ext, noSrcs, sh, nil, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("DrawTriangles(dst=ext, empty) = %v, want ErrInvalidArgument", err)
	}
	if err := g.DrawQuads(ext, noSrcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, w, h), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, u, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("DrawQuads(dst=ext) = %v, want ErrInvalidArgument", err)
	}
	// ClearDepth on external image is a no-op (matches depthless images).
	if err := ext.ClearDepth(1.0, image.Rect(0, 0, w, h)); err != nil {
		t.Errorf("ClearDepth on external image = %v, want nil", err)
	}
}

func TestExternalIOSurfaceGen0FirstSubmitDeferralAndUnusedDispose(t *testing.T) {
	// Case 1: Fresh Graphics (gen == 0) draw + immediate Dispose must NOT fire before GPU completion.
	t.Run("gen0_defer_until_gpu_done", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		if g.gen != 0 {
			t.Fatalf("fresh Graphics.gen = %d, want 0", g.gen)
		}
		const w, h = 17, 9
		surf := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
		fillTestIOSurface(t, surf, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, false)

		var releaseCount atomic.Int32
		released := make(chan struct{}, 2)
		ext, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
			releaseCount.Add(1)
			released <- struct{}{}
		})
		if err != nil {
			t.Fatalf("NewExternalIOSurfaceImage: %v", err)
		}

		prog, sh := compileCopySrc0Shader(t, g)
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		// Pin CB status as still Committed (in-flight) until we allow completion.
		var allowComplete atomic.Bool
		g.cbStatusFn = func(cb mtl.CommandBuffer) mtl.CommandBufferStatus {
			if !allowComplete.Load() {
				return mtl.CommandBufferStatusCommitted
			}
			return cb.Status()
		}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		vs, is := fullQuadVertices(w, h)
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		u := makeInternalUniforms(prog, w, h)
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		srcs[0] = ext
		if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
			t.Fatal(err)
		}
		// Dispose immediately in gen 0 before End!
		ext.Dispose()
		// Double dispose must be an idempotent no-op.
		ext.Dispose()
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}

		// Poll while CB 0 is still in flight: MUST NOT fire onRelease or decrement use count!
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases (in-flight): %v", err)
		}
		g.extDispatcher.Wait()
		if releaseCount.Load() != 0 {
			t.Fatalf("onRelease fired %d times while gen-0 CB still in flight, want 0", releaseCount.Load())
		}
		if !ioSurfaceInUse(surf) {
			t.Fatal("IOSurfaceIsInUse dropped to false while gen-0 CB still in flight")
		}

		// Now let CB 0 report real completion and poll.
		allowComplete.Store(true)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := g.PollExternalReleases(); err != nil {
				t.Fatalf("PollExternalReleases (completed): %v", err)
			}
			select {
			case <-released:
				g.extDispatcher.Wait()
				if got := releaseCount.Load(); got != 1 {
					t.Fatalf("releaseCount = %d, want 1", got)
				}
				if ioSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = true after retirement, want false")
				}
				return
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
		t.Fatal("timed out waiting for gen-0 onRelease after completion")
	})

	// Case 2: Never-used external image releases immediately on Dispose.
	t.Run("unused_immediate_dispose", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		surf := createTestIOSurface(t, 17, 9, graphicsdriver.IOSurfacePixelFormatRGBA, 4)
		var releaseCount atomic.Int32
		released := make(chan struct{}, 2)
		ext, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
			releaseCount.Add(1)
			released <- struct{}{}
		})
		if err != nil {
			t.Fatal(err)
		}
		if !ioSurfaceInUse(surf) {
			t.Fatal("IOSurfaceIsInUse = false after import")
		}
		ext.Dispose()
		ext.Dispose()
		select {
		case <-released:
		case <-time.After(time.Second):
			t.Fatal("unused external image did not fire onRelease immediately on Dispose")
		}
		if ioSurfaceInUse(surf) {
			t.Fatal("IOSurfaceIsInUse = true after unused Dispose")
		}
		if got := releaseCount.Load(); got != 1 {
			t.Fatalf("releaseCount = %d, want 1", got)
		}
	})
}

func TestExternalIOSurfaceMidFrameCommitAndRedraw(t *testing.T) {
	g := newClosableTestGraphics(t)
	const w, h = 17, 9
	surf := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
	want := fillTestIOSurface(t, surf, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, true)

	released := make(chan struct{}, 1)
	ext, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
		Surface: surf,
		Opaque:  true,
	}, func() {
		released <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}

	prog, sh := compileCopySrc0Shader(t, g)
	dst1, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer dst1.Dispose()
	dst2, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer dst2.Dispose()

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	vs, is := fullQuadVertices(w, h)
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	u := makeInternalUniforms(prog, w, h)
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = ext

	// Draw 1 -> ReadPixels triggers mid-frame commit in the same gen!
	if err := g.DrawTriangles(dst1, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	got1 := readAll(t, dst1, w, h, 4)
	if !bytes.Equal(got1, want) {
		t.Fatalf("dst1 mismatch at (0,0): got %v want %v", got1[:4], want[:4])
	}

	// Simulate encoder cap rollover before Draw 2 so a third CB is created in the same gen.
	if err := g.DrawTriangles(dst2, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	g.flushRenderCommandEncoderIfNeeded()
	g.encoders = maxEncodersPerCommandBuffer
	if err := g.DrawTriangles(dst2, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	ext.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	got2 := readAll(t, dst2, w, h, 4)
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got2, want) {
		t.Fatalf("dst2 mismatch at (0,0): got %v want %v", got2[:4], want[:4])
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases: %v", err)
		}
		select {
		case <-released:
			if ioSurfaceInUse(surf) {
				t.Fatal("IOSurfaceIsInUse = true after mid-frame commit + redraw retirement")
			}
			return
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Fatal("timed out waiting for onRelease")
}

func TestExternalIOSurfaceMalformedRejectionNoAbort(t *testing.T) {
	g := newClosableTestGraphics(t)
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}

	var called atomic.Bool
	cb := func() { called.Store(true) }

	// 1. Zero handle -> ErrInvalidArgument.
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Surface=0 err = %v, want ErrInvalidArgument", err)
	}

	// 2. Non-IOSurface CFType (CFStringRef) -> ErrInvalidArgument.
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: ioSurface.kSRGB}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("CFStringRef err = %v, want ErrInvalidArgument", err)
	}

	// 3. Mismatched BytesPerElement=1 with pixelFormat='BGRA' (would SIGABRT inside Metal without validation!).
	badBPE := createTestIOSurface(t, 64, 64, graphicsdriver.IOSurfacePixelFormatBGRA, 1)
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: badBPE}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("BytesPerElement=1 err = %v, want ErrInvalidArgument", err)
	}
	if ioSurfaceInUse(badBPE) {
		t.Error("rejected badBPE surface left in use")
	}

	// 4. Unsupported pixel format ('ARGB' = 0x41524742) and missing pixel format (0) -> ErrUnsupported.
	badPF := createTestIOSurface(t, 16, 16, 0x41524742, 4)
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: badPF}, cb); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("unsupported pixel format err = %v, want ErrUnsupported", err)
	}
	noPF := createTestIOSurface(t, 16, 16, 0, 4)
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: noPF}, cb); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("missing pixel format err = %v, want ErrUnsupported", err)
	}

	// 5. Planar NV12 surface -> ErrUnsupported.
	nv12 := createPlanarNV12TestIOSurface(t, 32, 32)
	if _, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: nv12}, cb); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("planar NV12 err = %v, want ErrUnsupported", err)
	}

	if called.Load() {
		t.Fatal("onRelease must never be called when import fails")
	}
}

func TestExternalIOSurfacePollErrorLatchAndSubmitWouldWait(t *testing.T) {
	t.Run("poll_latches_cbErr", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		const w, h = 8, 8
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		var status atomic.Int32
		status.Store(int32(mtl.CommandBufferStatusCommitted))
		g.cbStatusFn = func(cb mtl.CommandBuffer) mtl.CommandBufferStatus {
			return mtl.CommandBufferStatus(status.Load())
		}

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{
			Pixels: make([]byte, w*h*4),
			Region: image.Rect(0, 0, w, h),
		}}); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End while in flight: %v", err)
		}

		// Inject CommandBufferStatusError on PollExternalReleases.
		status.Store(int32(mtl.CommandBufferStatusError))
		pollErr := g.PollExternalReleases()
		if pollErr == nil {
			t.Fatal("PollExternalReleases = nil on errored CB, want non-nil")
		}
		var lost interface{ IsDeviceLost() bool }
		if !errors.As(pollErr, &lost) || !lost.IsDeviceLost() {
			t.Fatalf("PollExternalReleases err %v does not report IsDeviceLost", pollErr)
		}
		// Must also be latched in g.cbErr for the next End.
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		endErr := g.End(graphicsdriver.FlushModeEndFrame)
		if endErr == nil {
			t.Fatal("End after errored PollExternalReleases = nil, want latched error")
		}
		g.cbStatusFn = nil
	})

	t.Run("submit_would_wait", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		if g.SubmitWouldWait() {
			t.Fatal("SubmitWouldWait = true on idle driver, want false")
		}
		var fakeStatus atomic.Int32
		fakeStatus.Store(int32(mtl.CommandBufferStatusCommitted))
		g.cbStatusFn = func(cb mtl.CommandBuffer) mtl.CommandBufferStatus {
			return mtl.CommandBufferStatus(fakeStatus.Load())
		}
		// Populate 16 uncompleted command buffer slots in g.inFlight without actually blocking the queue.
		fake := &frameResources{
			gen: g.gen,
			cbs: make([]mtl.CommandBuffer, maxCommandBuffersInFlight),
		}
		g.inFlight = append(g.inFlight, fake)
		if !g.SubmitWouldWait() {
			t.Fatal("SubmitWouldWait = false with 16 uncompleted CBs, want true")
		}
		fakeStatus.Store(int32(mtl.CommandBufferStatusCompleted))
		if g.SubmitWouldWait() {
			t.Fatal("SubmitWouldWait = true when CBs are completed, want false")
		}
		g.inFlight = nil
		g.cbStatusFn = nil
	})
}

func TestExternalIOSurfaceTrimAndCloseDrain(t *testing.T) {
	// 1. Trim reclaims retired external images.
	t.Run("trim_reclaims_retired", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		const w, h = 17, 9
		surf := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
		released := make(chan struct{}, 1)
		ext, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
			released <- struct{}{}
		})
		if err != nil {
			t.Fatal(err)
		}
		prog, sh := compileCopySrc0Shader(t, g)
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		vs, is := fullQuadVertices(w, h)
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		u := makeInternalUniforms(prog, w, h)
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		srcs[0] = ext
		if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
			t.Fatal(err)
		}
		ext.Dispose()
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		if err := g.Trim(); err != nil {
			t.Fatalf("Trim: %v", err)
		}
		select {
		case <-released:
		case <-time.After(time.Second):
			t.Fatal("Trim did not reclaim retired external image")
		}
		if ioSurfaceInUse(surf) {
			t.Fatal("IOSurfaceIsInUse = true after Trim")
		}
	})

	// 2. Close drains BOTH live and retired external images once, without deadlocking re-entrant callbacks.
	t.Run("close_drains_live_and_retired", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		const w, h = 17, 9
		surfLive := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
		surfRetired := createTestIOSurface(t, w, h, graphicsdriver.IOSurfacePixelFormatRGBA, 4)

		var liveCount, retiredCount atomic.Int32
		liveDone := make(chan struct{}, 2)
		retiredDone := make(chan struct{}, 2)

		extLive, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surfLive}, func() {
			// Re-entrant QueryIOSurfaceInfo during/after Close must not deadlock.
			_ = g.QueryIOSurfaceInfo()
			liveCount.Add(1)
			liveDone <- struct{}{}
		})
		if err != nil {
			t.Fatal(err)
		}
		extRetired, _, _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surfRetired}, func() {
			retiredCount.Add(1)
			retiredDone <- struct{}{}
		})
		if err != nil {
			t.Fatal(err)
		}

		prog, sh := compileCopySrc0Shader(t, g)
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		vs, is := fullQuadVertices(w, h)
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		u := makeInternalUniforms(prog, w, h)
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		srcs[0] = extRetired
		srcs[1] = extLive
		if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, u, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
			t.Fatal(err)
		}
		// Dispose only extRetired; leave extLive undisposed until Close!
		extRetired.Dispose()

		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Dispose on extLive after Close must be a safe no-op (no double release/callback).
		extLive.Dispose()
		// Close idempotency.
		if err := g.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		// PollExternalReleases after Close must return nil safely.
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases after Close: %v", err)
		}

		for _, ch := range []chan struct{}{liveDone, retiredDone} {
			select {
			case <-ch:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for Close drain callback")
			}
		}
		g.extDispatcher.Wait()
		if liveCount.Load() != 1 || retiredCount.Load() != 1 {
			t.Fatalf("callback counts live=%d retired=%d, want 1, 1", liveCount.Load(), retiredCount.Load())
		}
		if ioSurfaceInUse(surfLive) || ioSurfaceInUse(surfRetired) {
			t.Fatalf("surfaces still in use after Close: live=%v retired=%v", ioSurfaceInUse(surfLive), ioSurfaceInUse(surfRetired))
		}
	})
}
