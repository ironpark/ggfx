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
	"fmt"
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

// newExternalIOSurfaceImage imports a surface of one plane, and returns its image and size.
func (g *Graphics) newExternalIOSurfaceImage(desc graphicsdriver.IOSurfaceDesc, onRelease func()) (graphicsdriver.Image, int, int, error) {
	res, err := g.NewExternalIOSurfaceImage(desc, onRelease)
	if err != nil {
		return nil, 0, 0, err
	}
	if res.IsNV12() {
		res.Dispose()
		return nil, 0, 0, errors.New("metal: the surface has two planes, not one")
	}
	return res.Image, res.Width, res.Height, nil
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

// planarTestSyms is what the tests of planar surfaces call in IOSurface and Core Foundation
// besides what the driver itself loads.
var planarTestSyms struct {
	once sync.Once
	err  error

	baseAddressOfPlane, arrayCreate, arrayCallBacks, stringCreate uintptr
	kPlaneInfo, kPlaneWidth, kPlaneHeight, kPlaneBytesPerElement  uintptr
	kPlaneBytesPerRow, kPlaneOffset, kPlaneSize, kAllocSize       uintptr
}

func loadPlanarTestSyms(t *testing.T) {
	t.Helper()
	if err := loadIOSurface(); err != nil {
		t.Fatalf("loadIOSurface: %v", err)
	}
	f := &planarTestSyms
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
		var errs []error
		fn := func(lib, name string) uintptr {
			p, err := purego.Dlsym(libs[lib], name)
			if err != nil {
				errs = append(errs, err)
			}
			return p
		}
		constant := func(lib, name string) uintptr {
			p := fn(lib, name)
			if p == 0 {
				return 0
			}
			return **(**uintptr)(unsafe.Pointer(&p))
		}
		f.baseAddressOfPlane = fn("IOSurface", "IOSurfaceGetBaseAddressOfPlane")
		f.kPlaneInfo = constant("IOSurface", "kIOSurfacePlaneInfo")
		f.kPlaneWidth = constant("IOSurface", "kIOSurfacePlaneWidth")
		f.kPlaneHeight = constant("IOSurface", "kIOSurfacePlaneHeight")
		f.kPlaneBytesPerElement = constant("IOSurface", "kIOSurfacePlaneBytesPerElement")
		f.kPlaneBytesPerRow = constant("IOSurface", "kIOSurfacePlaneBytesPerRow")
		f.kPlaneOffset = constant("IOSurface", "kIOSurfacePlaneOffset")
		f.kPlaneSize = constant("IOSurface", "kIOSurfacePlaneSize")
		f.kAllocSize = constant("IOSurface", "kIOSurfaceAllocSize")
		f.arrayCreate = fn("CoreFoundation", "CFArrayCreate")
		// The callbacks are a struct, passed by its address.
		f.arrayCallBacks = fn("CoreFoundation", "kCFTypeArrayCallBacks")
		f.stringCreate = fn("CoreFoundation", "CFStringCreateWithCString")
		f.err = errors.Join(errs...)
	})
	if f.err != nil {
		t.Fatalf("load planar IOSurface test symbols: %v", f.err)
	}
}

// testPlaneSpec is one plane of a test surface. A zero bpr, offset or size is left to IOSurface.
type testPlaneSpec struct {
	w, h, bpe         int
	bpr, offset, size int
}

// testSurfaceSpec is a test surface with planes. A zero allocSize is left to IOSurface.
type testSurfaceSpec struct {
	pf        uint32
	w, h      int
	planes    []testPlaneSpec
	allocSize int
}

// nv12TestSurfaceSpec returns the layout of a w x h NV12 surface of pixel format pf as a decoder
// gives it: a chroma plane of half the size, rounded up, and rows padded to 64 bytes.
func nv12TestSurfaceSpec(pf uint32, w, h int) testSurfaceSpec {
	uvW, uvH := (w+1)/2, (h+1)/2
	yBPR := (w + 63) &^ 63
	uvBPR := (uvW*2 + 63) &^ 63
	return testSurfaceSpec{
		pf: pf,
		w:  w,
		h:  h,
		planes: []testPlaneSpec{
			{w: w, h: h, bpe: 1, bpr: yBPR, offset: 0, size: yBPR * h},
			{w: uvW, h: uvH, bpe: 2, bpr: uvBPR, offset: yBPR * h, size: uvBPR * uvH},
		},
		allocSize: yBPR*h + uvBPR*uvH,
	}
}

// createPlanarTestIOSurface makes the surface of spec, released when the test ends. It returns 0
// if IOSurface refuses the layout.
func createPlanarTestIOSurface(t *testing.T, spec testSurfaceSpec) uintptr {
	t.Helper()
	loadPlanarTestSyms(t)
	s := &ioSurface
	f := &planarTestSyms
	num := func(v int) uintptr {
		n := int32(v)
		r, _, _ := purego.SyscallN(s.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&n)))
		return r
	}
	newDict := func(kvs [][2]uintptr) uintptr {
		d, _, _ := purego.SyscallN(s.dictCreate, 0, 0, s.keyCallbacks, s.valueCallbacks)
		for _, kv := range kvs {
			purego.SyscallN(s.dictSet, d, kv[0], kv[1])
			purego.SyscallN(s.cfRelease, kv[1])
		}
		return d
	}

	planes := make([]uintptr, len(spec.planes))
	for i, p := range spec.planes {
		kvs := [][2]uintptr{
			{f.kPlaneWidth, num(p.w)},
			{f.kPlaneHeight, num(p.h)},
			{f.kPlaneBytesPerElement, num(p.bpe)},
		}
		if p.bpr != 0 {
			kvs = append(kvs, [2]uintptr{f.kPlaneBytesPerRow, num(p.bpr)})
		}
		if p.size != 0 {
			kvs = append(kvs, [2]uintptr{f.kPlaneOffset, num(p.offset)}, [2]uintptr{f.kPlaneSize, num(p.size)})
		}
		planes[i] = newDict(kvs)
		defer purego.SyscallN(s.cfRelease, planes[i])
	}

	kvs := [][2]uintptr{
		{s.kWidth, num(spec.w)},
		{s.kHeight, num(spec.h)},
		{s.kPixelFormat, num(int(int32(spec.pf)))},
	}
	if spec.allocSize != 0 {
		kvs = append(kvs, [2]uintptr{f.kAllocSize, num(spec.allocSize)})
	}
	dict := newDict(kvs)
	defer purego.SyscallN(s.cfRelease, dict)
	if len(planes) > 0 {
		arr, _, _ := purego.SyscallN(f.arrayCreate, 0, uintptr(unsafe.Pointer(&planes[0])), uintptr(len(planes)), f.arrayCallBacks)
		defer purego.SyscallN(s.cfRelease, arr)
		purego.SyscallN(s.dictSet, dict, f.kPlaneInfo, arr)
	}

	surf, _, _ := purego.SyscallN(s.create, dict)
	if surf != 0 {
		t.Cleanup(func() {
			purego.SyscallN(s.cfRelease, surf)
		})
	}
	return surf
}

// createNV12TestIOSurface makes a well-formed w x h NV12 surface of pixel format pf.
func createNV12TestIOSurface(t *testing.T, pf uint32, w, h int) uintptr {
	t.Helper()
	surf := createPlanarTestIOSurface(t, nv12TestSurfaceSpec(pf, w, h))
	if surf == 0 {
		t.Fatalf("IOSurfaceCreate(%dx%d, pf=0x%08x, 2 planes) returned 0", w, h, pf)
	}
	return surf
}

// nv12TestY returns the Y sample at (x, y) of the pattern fillNV12TestIOSurface writes. No two
// neighbors are alike, on either axis.
func nv12TestY(x, y int) byte {
	return byte(16 + (x*7+y*13)%220)
}

// nv12TestCbCr returns the Cb and Cr samples at (x, y) of the chroma plane of that pattern.
func nv12TestCbCr(x, y int) (cb, cr byte) {
	return byte(16 + (x*29+y*5)%225), byte(240 - (x*3+y*31)%225)
}

// fillNV12TestIOSurface writes the test pattern into the planes of the w x h NV12 surface surf,
// and 0xEE into the padding of every row, which nothing may show.
func fillNV12TestIOSurface(t *testing.T, surf uintptr, w, h int) {
	t.Helper()
	loadPlanarTestSyms(t)
	if r, _, _ := purego.SyscallN(ioSurface.lock, surf, 0, 0); int32(r) != 0 {
		t.Fatalf("IOSurfaceLock failed: %d", int32(r))
	}
	defer purego.SyscallN(ioSurface.unlock, surf, 0, 0)

	plane := func(index uintptr, minBPR, rows int) ([]byte, int) {
		base, _, _ := purego.SyscallN(planarTestSyms.baseAddressOfPlane, surf, index)
		bpr, _, _ := purego.SyscallN(ioSurface.getBytesPerRowOfPlane, surf, index)
		if base == 0 || int(bpr) < minBPR {
			t.Fatalf("invalid mapping of plane %d: base=%x bytesPerRow=%d", index, base, bpr)
		}
		return unsafe.Slice(*(**byte)(unsafe.Pointer(&base)), int(bpr)*rows), int(bpr)
	}
	uvW, uvH := (w+1)/2, (h+1)/2

	mem, bpr := plane(0, w, h)
	for y := range h {
		row := mem[y*bpr : (y+1)*bpr]
		for x := range row {
			row[x] = 0xEE
		}
		for x := range w {
			row[x] = nv12TestY(x, y)
		}
	}
	mem, bpr = plane(1, uvW*2, uvH)
	for y := range uvH {
		row := mem[y*bpr : (y+1)*bpr]
		for x := range row {
			row[x] = 0xEE
		}
		for x := range uvW {
			row[2*x], row[2*x+1] = nv12TestCbCr(x, y)
		}
	}
}

// nv12TestPlanePixels returns what compileNV12PlanesShader draws of a w x h surface that
// fillNV12TestIOSurface filled: (Y, Cb, Cr, 255) for every pixel.
func nv12TestPlanePixels(w, h int) []byte {
	want := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			o := (y*w + x) * 4
			want[o] = nv12TestY(x, y)
			want[o+1], want[o+2] = nv12TestCbCr(x/2, y/2)
			want[o+3] = 0xff
		}
	}
	return want
}

// compileNV12PlanesShader compiles a shader that shows the samples of an NV12 image as they are:
// the Y of source 0 in red, and the Cb and Cr of source 1, at half the position, in green and blue.
func compileNV12PlanesShader(t *testing.T, g *Graphics) (*shader.Program, graphicsdriver.Shader) {
	t.Helper()
	prog, err := shader.CompileUser([]byte(`
fn fragment(v: Vertex) -> vec4f {
	let y = src0_unsafe_at(v.src_pos).x;
	let c = src1_unsafe_at(v.src_pos * 0.5).xy;
	return vec4f(y, c.x, c.y, 1.0);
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

// drawNV12Planes draws the planes of res over all of dst, a w x h image, with the shader of
// compileNV12PlanesShader. A frame must be open.
func drawNV12Planes(t *testing.T, g *Graphics, dst graphicsdriver.Image, res graphicsdriver.ExternalImageResult, prog *shader.Program, sh graphicsdriver.Shader, w, h int) {
	t.Helper()
	vs, is := fullQuadVertices(float32(w), float32(h))
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatalf("SetVertices: %v", err)
	}
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = res.Image
	srcs[1] = res.UVImage
	if err := g.DrawTriangles(dst, srcs, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, makeInternalUniforms(prog, w, h), graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles: %v", err)
	}
}

// setTestIOSurfaceYCbCrMatrix sets the "IOSurfaceYCbCrMatrix" value of surf to the string name.
func setTestIOSurfaceYCbCrMatrix(t *testing.T, surf uintptr, name string) {
	t.Helper()
	loadPlanarTestSyms(t)
	if ioSurface.kYCbCrMatrix == 0 {
		t.Skip("kIOSurfaceYCbCrMatrix is not exported by this macOS")
	}
	cstr := append([]byte(name), 0)
	str, _, _ := purego.SyscallN(planarTestSyms.stringCreate, 0, uintptr(unsafe.Pointer(&cstr[0])), kCFStringEncodingUTF8)
	if str == 0 {
		t.Fatalf("CFStringCreateWithCString(%q) returned 0", name)
	}
	defer purego.SyscallN(ioSurface.cfRelease, str)
	purego.SyscallN(ioSurface.setValue, surf, ioSurface.kYCbCrMatrix, str)
}

// waitExternalRelease polls g until released is signaled.
func waitExternalRelease(t *testing.T, g *Graphics, released <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := g.PollExternalReleases(); err != nil {
			t.Fatalf("PollExternalReleases: %v", err)
		}
		select {
		case <-released:
			return
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Fatal("timed out waiting for onRelease")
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
	for _, pf := range []uint32{graphicsdriver.IOSurfacePixelFormatNV12Limited, graphicsdriver.IOSurfacePixelFormatNV12Full} {
		if !slices.Contains(info.PixelFormats, pf) {
			t.Errorf("PixelFormats %v missing NV12 format 0x%08x", info.PixelFormats, pf)
		}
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
				if !q.Available || len(q.PixelFormats) != 4 {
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
				ext, gotW, gotH, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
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
	ext, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, nil)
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
		ext, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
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
		ext, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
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
	ext, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{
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
	if _, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: 0}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Surface=0 err = %v, want ErrInvalidArgument", err)
	}

	// 2. Non-IOSurface CFType (CFStringRef) -> ErrInvalidArgument.
	if _, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: ioSurface.kSRGB}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("CFStringRef err = %v, want ErrInvalidArgument", err)
	}

	// 3. Mismatched BytesPerElement=1 with pixelFormat='BGRA' (would SIGABRT inside Metal without validation!).
	badBPE := createTestIOSurface(t, 64, 64, graphicsdriver.IOSurfacePixelFormatBGRA, 1)
	if _, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: badBPE}, cb); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("BytesPerElement=1 err = %v, want ErrInvalidArgument", err)
	}
	if ioSurfaceInUse(badBPE) {
		t.Error("rejected badBPE surface left in use")
	}

	// 4. Unsupported pixel format ('ARGB' = 0x41524742) and missing pixel format (0) -> ErrUnsupported.
	badPF := createTestIOSurface(t, 16, 16, 0x41524742, 4)
	if _, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: badPF}, cb); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("unsupported pixel format err = %v, want ErrUnsupported", err)
	}
	noPF := createTestIOSurface(t, 16, 16, 0, 4)
	if _, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: noPF}, cb); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("missing pixel format err = %v, want ErrUnsupported", err)
	}

	// 5. A surface of a single-plane format that has planes -> ErrUnsupported.
	planar := nv12TestSurfaceSpec(graphicsdriver.IOSurfacePixelFormatBGRA, 32, 32)
	if surf := createPlanarTestIOSurface(t, planar); surf == 0 {
		t.Log("IOSurface refuses a planar 'BGRA' surface: nothing to reject")
	} else {
		if _, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, cb); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("planar 'BGRA' err = %v, want ErrUnsupported", err)
		}
		if ioSurfaceInUse(surf) {
			t.Error("rejected planar 'BGRA' surface left in use")
		}
	}

	// 6. A YUV option that is none of the constants -> ErrInvalidArgument, whatever the format.
	good := createTestIOSurface(t, 16, 16, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
	for _, desc := range []graphicsdriver.IOSurfaceDesc{
		{Surface: good, YUVMatrix: graphicsdriver.YUVMatrixBT2020 + 1},
		{Surface: good, YUVRange: graphicsdriver.YUVRangeFull + 1},
	} {
		if _, err := g.NewExternalIOSurfaceImage(desc, cb); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("YUV options (%d, %d) err = %v, want ErrInvalidArgument", desc.YUVMatrix, desc.YUVRange, err)
		}
	}
	if ioSurfaceInUse(good) {
		t.Error("surface of a rejected import left in use")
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
		ext, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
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

		extLive, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surfLive}, func() {
			// Re-entrant QueryIOSurfaceInfo during/after Close must not deadlock.
			_ = g.QueryIOSurfaceInfo()
			liveCount.Add(1)
			liveDone <- struct{}{}
		})
		if err != nil {
			t.Fatal(err)
		}
		extRetired, _, _, err := g.newExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surfRetired}, func() {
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

var nv12TestFormats = []struct {
	name     string
	pf       uint32
	yuvRange graphicsdriver.YUVRange
}{
	{"420v", graphicsdriver.IOSurfacePixelFormatNV12Limited, graphicsdriver.YUVRangeLimited},
	{"420f", graphicsdriver.IOSurfacePixelFormatNV12Full, graphicsdriver.YUVRangeFull},
}

// TestExternalNV12ImportPlanesAndReadback imports real '420v' and '420f' surfaces of even and odd
// sizes and checks the two images of each: their sizes, the range of the format, that a shader
// reads from them the samples the surface holds, texel for texel, that neither is read with
// ReadPixels, and that the surface is let go of once, after both are disposed.
func TestExternalNV12ImportPlanesAndReadback(t *testing.T) {
	sizes := []struct{ w, h int }{{1, 1}, {5, 3}, {17, 9}, {1920, 1088}}
	for _, fc := range nv12TestFormats {
		for _, sz := range sizes {
			t.Run(fmt.Sprintf("%s_%dx%d", fc.name, sz.w, sz.h), func(t *testing.T) {
				g := newClosableTestGraphics(t)
				w, h := sz.w, sz.h
				uvW, uvH := (w+1)/2, (h+1)/2

				surf := createNV12TestIOSurface(t, fc.pf, w, h)
				fillNV12TestIOSurface(t, surf, w, h)
				if ioSurfaceInUse(surf) {
					t.Fatal("fresh IOSurface unexpectedly in use before import")
				}

				var releaseCount atomic.Int32
				released := make(chan struct{}, 4)
				// Opaque says nothing of a surface without alpha, and is not an error.
				res, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf, Opaque: true}, func() {
					releaseCount.Add(1)
					released <- struct{}{}
				})
				if err != nil {
					t.Fatalf("NewExternalIOSurfaceImage: %v", err)
				}
				if !res.IsNV12() || res.Image == nil || res.UVImage == nil || res.Image == res.UVImage {
					t.Fatalf("result is not two images: %+v", res)
				}
				if res.Width != w || res.Height != h || res.UVWidth != uvW || res.UVHeight != uvH {
					t.Fatalf("sizes = %dx%d and %dx%d, want %dx%d and %dx%d", res.Width, res.Height, res.UVWidth, res.UVHeight, w, h, uvW, uvH)
				}
				if res.YUVRange != fc.yuvRange {
					t.Errorf("YUVRange = %d, want %d", res.YUVRange, fc.yuvRange)
				}
				if res.YUVMatrix != graphicsdriver.YUVMatrixDefault {
					t.Errorf("YUVMatrix = %d, want the default for a surface that names none", res.YUVMatrix)
				}
				if !ioSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = false after import, want true")
				}
				yImg, uvImg := res.Image.(*Image), res.UVImage.(*Image)
				if got := yImg.texture.PixelFormat(); got != mtl.PixelFormatR8UNorm {
					t.Errorf("Y texture format = %d, want R8Unorm", got)
				}
				if got := uvImg.texture.PixelFormat(); got != mtl.PixelFormatRG8UNorm {
					t.Errorf("CbCr texture format = %d, want RG8Unorm", got)
				}
				if yImg.extResource != uvImg.extResource || yImg.extResource.planeRefs != 2 {
					t.Fatalf("the planes do not share one backing of two references")
				}

				prog, sh := compileNV12PlanesShader(t, g)
				dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatalf("NewImage: %v", err)
				}
				defer dst.Dispose()

				if err := g.Begin(); err != nil {
					t.Fatalf("Begin: %v", err)
				}
				// A plane is not RGBA8 pixels: reading one is refused, on both readback paths.
				for _, forceBlit := range []bool{false, true} {
					g.forceBlitReadbackForTest = forceBlit
					for name, img := range map[string]graphicsdriver.Image{"Y": res.Image, "CbCr": res.UVImage} {
						err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)}})
						if !errors.Is(err, errors.ErrUnsupported) {
							t.Errorf("ReadPixels(%s plane, blit=%v) = %v, want ErrUnsupported", name, forceBlit, err)
						}
					}
				}
				g.forceBlitReadbackForTest = false
				if yImg.extResource.used {
					t.Error("a refused ReadPixels marked the backing as used")
				}

				drawNV12Planes(t, g, dst, res, prog, sh, w, h)
				got := readAll(t, dst, w, h, 4)

				// The Y plane goes first: the backing stays, for the chroma plane.
				res.Image.Dispose()
				res.Image.Dispose()
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatalf("End: %v", err)
				}

				want := nv12TestPlanePixels(w, h)
				if !bytes.Equal(got, want) {
					for i := 0; i < len(want); i += 4 {
						if !bytes.Equal(got[i:i+4], want[i:i+4]) {
							t.Fatalf("pixel (%d, %d) = %v, want %v (Y, Cb, Cr, 255)", (i/4)%w, (i/4)/w, got[i:i+4], want[i:i+4])
						}
					}
				}

				if err := g.Trim(); err != nil {
					t.Fatalf("Trim: %v", err)
				}
				g.extDispatcher.Wait()
				if n := releaseCount.Load(); n != 0 {
					t.Fatalf("onRelease fired %d times with the chroma plane not disposed", n)
				}
				if !ioSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = false with the chroma plane not disposed")
				}
				if uvImg.extResource == nil || uvImg.extResource.planeRefs != 1 {
					t.Fatal("the chroma plane lost its backing when the Y plane was disposed")
				}

				// The last plane goes in a frame of its own, as a disposal always does.
				if err := g.Begin(); err != nil {
					t.Fatalf("Begin: %v", err)
				}
				res.UVImage.Dispose()
				res.UVImage.Dispose()
				if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatalf("End: %v", err)
				}
				waitExternalRelease(t, g, released)
				g.extDispatcher.Wait()
				if n := releaseCount.Load(); n != 1 {
					t.Fatalf("onRelease fired %d times, want 1", n)
				}
				if ioSurfaceInUse(surf) {
					t.Fatal("IOSurfaceIsInUse = true after onRelease fired")
				}
				if len(g.liveExternal) != 0 || len(g.liveExternalBackings) != 0 || len(g.retiredExternal) != 0 {
					t.Fatalf("external images left tracked: %d images, %d backings, %d retired", len(g.liveExternal), len(g.liveExternalBackings), len(g.retiredExternal))
				}
			})
		}
	}
}

// TestExternalNV12YCbCrMatrixDetection checks that the matrix an import reports is the one the
// surface names in its "IOSurfaceYCbCrMatrix" value, as a CVPixelBuffer sets it, and the default
// for a surface that names none or none ggfx knows.
func TestExternalNV12YCbCrMatrixDetection(t *testing.T) {
	g := newClosableTestGraphics(t)
	loadPlanarTestSyms(t)

	importMatrix := func(t *testing.T, surf uintptr) graphicsdriver.YUVMatrix {
		t.Helper()
		res, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, nil)
		if err != nil {
			t.Fatalf("NewExternalIOSurfaceImage: %v", err)
		}
		res.Dispose()
		if ioSurfaceInUse(surf) {
			t.Fatal("an unused import left the surface in use after Dispose")
		}
		return res.YUVMatrix
	}

	for _, tc := range []struct {
		name  string
		value string
		want  graphicsdriver.YUVMatrix
	}{
		{"BT601", "ITU_R_601_4", graphicsdriver.YUVMatrixBT601},
		{"BT709", "ITU_R_709_2", graphicsdriver.YUVMatrixBT709},
		{"BT2020", "ITU_R_2020", graphicsdriver.YUVMatrixBT2020},
		{"unknown", "SMPTE_240M_1995", graphicsdriver.YUVMatrixDefault},
		{"prefix", "ITU_R_709", graphicsdriver.YUVMatrixDefault},
		{"suffix", "ITU_R_709_2_", graphicsdriver.YUVMatrixDefault},
		{"empty", "", graphicsdriver.YUVMatrixDefault},
		{"long", "ITU_R_2020_and_a_name_that_does_not_fit_the_buffer_it_is_read_into", graphicsdriver.YUVMatrixDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fc := range nv12TestFormats {
				surf := createNV12TestIOSurface(t, fc.pf, 17, 9)
				setTestIOSurfaceYCbCrMatrix(t, surf, tc.value)
				if got := importMatrix(t, surf); got != tc.want {
					t.Errorf("%s with %q: YUVMatrix = %d, want %d", fc.name, tc.value, got, tc.want)
				}
			}
		})
	}

	t.Run("missing", func(t *testing.T) {
		surf := createNV12TestIOSurface(t, graphicsdriver.IOSurfacePixelFormatNV12Limited, 17, 9)
		if got := importMatrix(t, surf); got != graphicsdriver.YUVMatrixDefault {
			t.Errorf("YUVMatrix = %d, want the default", got)
		}
	})

	t.Run("non_string", func(t *testing.T) {
		if ioSurface.kYCbCrMatrix == 0 {
			t.Skip("kIOSurfaceYCbCrMatrix is not exported by this macOS")
		}
		surf := createNV12TestIOSurface(t, graphicsdriver.IOSurfacePixelFormatNV12Limited, 17, 9)
		// A CFNumber, whose bytes are not those of a CFString: it is told apart by its type.
		v := int32(709)
		num, _, _ := purego.SyscallN(ioSurface.numCreate, 0, cfNumberSInt32Type, uintptr(unsafe.Pointer(&v)))
		purego.SyscallN(ioSurface.setValue, surf, ioSurface.kYCbCrMatrix, num)
		purego.SyscallN(ioSurface.cfRelease, num)
		if got := importMatrix(t, surf); got != graphicsdriver.YUVMatrixDefault {
			t.Errorf("YUVMatrix = %d, want the default", got)
		}
	})

	// The matrix is read with symbols the loader does without. Without any one of them there is
	// no matrix to tell, and the import is as that of a surface that names none.
	t.Run("optional_symbols_missing", func(t *testing.T) {
		surf := createNV12TestIOSurface(t, graphicsdriver.IOSurfacePixelFormatNV12Full, 17, 9)
		setTestIOSurfaceYCbCrMatrix(t, surf, "ITU_R_601_4")
		if got := importMatrix(t, surf); got != graphicsdriver.YUVMatrixBT601 {
			t.Fatalf("YUVMatrix = %d, want BT.601 with every symbol loaded", got)
		}
		for name, sym := range map[string]*uintptr{
			"IOSurfaceCopyValue":    &ioSurface.copyValue,
			"kIOSurfaceYCbCrMatrix": &ioSurface.kYCbCrMatrix,
			"CFStringGetTypeID":     &ioSurface.cfStringGetTypeID,
			"CFStringGetCString":    &ioSurface.cfStringGetCString,
		} {
			saved := *sym
			*sym = 0
			got := importMatrix(t, surf)
			*sym = saved
			if got != graphicsdriver.YUVMatrixDefault {
				t.Errorf("without %s: YUVMatrix = %d, want the default", name, got)
			}
		}
	})

	// A surface of one plane has no matrix, whatever it names.
	t.Run("single_plane", func(t *testing.T) {
		surf := createTestIOSurface(t, 17, 9, graphicsdriver.IOSurfacePixelFormatBGRA, 4)
		setTestIOSurfaceYCbCrMatrix(t, surf, "ITU_R_601_4")
		res, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, nil)
		if err != nil {
			t.Fatalf("NewExternalIOSurfaceImage: %v", err)
		}
		defer res.Dispose()
		if res.IsNV12() || res.UVWidth != 0 || res.UVHeight != 0 || res.YUVMatrix != graphicsdriver.YUVMatrixDefault || res.YUVRange != graphicsdriver.YUVRangeDefault {
			t.Errorf("result of a 'BGRA' surface = %+v, want one image and no YUV metadata", res)
		}
	})
}

// TestExternalNV12LayoutValidation checks every rule of the layout of an NV12 surface, on what
// IOSurface would tell of it: a surface that breaks one aborts the process inside Metal.
func TestExternalNV12LayoutValidation(t *testing.T) {
	const maxSize = 16384
	valid := func(w, h uint64) ioSurfaceNV12Info {
		uvW, uvH := (w+1)/2, (h+1)/2
		return ioSurfaceNV12Info{
			planeCount: 2,
			w:          w,
			h:          h,
			allocSize:  w*h + uvW*2*uvH,
			y:          ioSurfacePlane{w: w, h: h, bpe: 1, bpr: w, elemW: 1, elemH: 1},
			uv:         ioSurfacePlane{w: uvW, h: uvH, bpe: 2, bpr: uvW * 2, elemW: 1, elemH: 1},
		}
	}

	for _, sz := range [][2]uint64{{1, 1}, {2, 2}, {5, 3}, {17, 9}, {1920, 1080}, {1920, 1088}, {maxSize, maxSize}, {maxSize, 1}, {1, maxSize}} {
		info := valid(sz[0], sz[1])
		got, err := info.layout(maxSize)
		if err != nil {
			t.Errorf("%dx%d: %v", sz[0], sz[1], err)
			continue
		}
		want := nv12Layout{w: int(sz[0]), h: int(sz[1]), uvW: int(sz[0]+1) / 2, uvH: int(sz[1]+1) / 2}
		if got != want {
			t.Errorf("%dx%d: layout = %+v, want %+v", sz[0], sz[1], got, want)
		}
		// Rows and an allocation with padding are as good.
		info.y.bpr += 64
		info.uv.bpr += 64
		info.allocSize = info.y.bpr*info.y.h + info.uv.bpr*info.uv.h + 4096
		if _, err := info.layout(maxSize); err != nil {
			t.Errorf("%dx%d with padding: %v", sz[0], sz[1], err)
		}
	}

	const huge = 1 << 63
	for _, tc := range []struct {
		name   string
		w, h   uint64
		mutate func(info *ioSurfaceNV12Info)
	}{
		{"no_planes", 16, 16, func(i *ioSurfaceNV12Info) { i.planeCount = 0 }},
		{"one_plane", 16, 16, func(i *ioSurfaceNV12Info) { i.planeCount = 1 }},
		{"three_planes", 16, 16, func(i *ioSurfaceNV12Info) { i.planeCount = 3 }},
		{"zero_width", 16, 16, func(i *ioSurfaceNV12Info) { i.w = 0 }},
		{"zero_height", 16, 16, func(i *ioSurfaceNV12Info) { i.h = 0 }},
		{"width_over_max", 16, 16, func(i *ioSurfaceNV12Info) { *i = valid(maxSize+1, 16) }},
		{"height_over_max", 16, 16, func(i *ioSurfaceNV12Info) { *i = valid(16, maxSize+1) }},
		{"y_narrower", 16, 16, func(i *ioSurfaceNV12Info) { i.y.w = 15 }},
		{"y_wider", 16, 16, func(i *ioSurfaceNV12Info) { i.y.w = 17 }},
		{"y_shorter", 16, 16, func(i *ioSurfaceNV12Info) { i.y.h = 15 }},
		{"y_taller", 16, 16, func(i *ioSurfaceNV12Info) { i.y.h = 17 }},
		{"y_element_width", 16, 16, func(i *ioSurfaceNV12Info) { i.y.elemW = 2 }},
		{"y_element_height", 16, 16, func(i *ioSurfaceNV12Info) { i.y.elemH = 2 }},
		{"y_element_zero", 16, 16, func(i *ioSurfaceNV12Info) { i.y.elemW, i.y.elemH = 0, 0 }},
		{"y_bpe_0", 16, 16, func(i *ioSurfaceNV12Info) { i.y.bpe = 0 }},
		{"y_bpe_2", 16, 16, func(i *ioSurfaceNV12Info) { i.y.bpe = 2 }},
		{"y_bpr_short", 16, 16, func(i *ioSurfaceNV12Info) { i.y.bpr = 15 }},
		{"y_bpr_zero", 16, 16, func(i *ioSurfaceNV12Info) { i.y.bpr = 0 }},
		// A chroma plane of half the size rounded down has nothing under a last odd column or row.
		{"uv_floor_width", 17, 9, func(i *ioSurfaceNV12Info) { i.uv.w = 8 }},
		{"uv_floor_height", 17, 9, func(i *ioSurfaceNV12Info) { i.uv.h = 4 }},
		{"uv_floor_1x1", 1, 1, func(i *ioSurfaceNV12Info) { i.uv.w, i.uv.h = 0, 0 }},
		{"uv_full_size", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.w, i.uv.h = 16, 16 }},
		{"uv_wider", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.w = 9 }},
		{"uv_taller", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.h = 9 }},
		{"uv_element_width", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.elemW = 2 }},
		{"uv_element_height", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.elemH = 2 }},
		{"uv_bpe_1", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.bpe = 1 }},
		{"uv_bpe_4", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.bpe = 4 }},
		{"uv_bpr_short", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.bpr = 15 }},
		{"uv_bpr_one_plane_wide", 17, 9, func(i *ioSurfaceNV12Info) { i.uv.bpr = 17 }},
		{"alloc_one_byte_short", 16, 16, func(i *ioSurfaceNV12Info) { i.allocSize-- }},
		{"alloc_y_only", 16, 16, func(i *ioSurfaceNV12Info) { i.allocSize = 16 * 16 }},
		{"alloc_zero", 16, 16, func(i *ioSurfaceNV12Info) { i.allocSize = 0 }},
		// Sizes whose products or whose sum wrap a uint64 are not taken for small ones.
		{"y_bytes_overflow", 16, 16, func(i *ioSurfaceNV12Info) { i.y.bpr = huge; i.allocSize = ^uint64(0) }},
		{"uv_bytes_overflow", 16, 16, func(i *ioSurfaceNV12Info) { i.uv.bpr = huge; i.allocSize = ^uint64(0) }},
		{"sum_overflow", 16, 1, func(i *ioSurfaceNV12Info) {
			i.y.bpr = ^uint64(0) - 15
			i.uv.bpr = 16
			i.allocSize = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := valid(tc.w, tc.h)
			tc.mutate(&info)
			if got, err := info.layout(maxSize); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("layout(%+v) = %+v, %v, want ErrInvalidArgument", info, got, err)
			}
		})
	}
}

// TestExternalNV12MalformedRejectionNoAbort imports real surfaces that claim to be NV12 with
// planes that are not, which Metal would abort the process on, with the validation layer or
// without, and checks that each is refused with nothing kept of it.
func TestExternalNV12MalformedRejectionNoAbort(t *testing.T) {
	g := newClosableTestGraphics(t)
	loadPlanarTestSyms(t)

	var called atomic.Bool
	cb := func() { called.Store(true) }

	created := 0
	for _, fc := range nv12TestFormats {
		for _, tc := range []struct {
			name string
			spec func(spec *testSurfaceSpec)
		}{
			// No planes at all: 4 bytes an element, as a 'BGRA' surface has.
			{"no_planes", func(s *testSurfaceSpec) { s.planes = nil; s.allocSize = 0 }},
			{"one_plane", func(s *testSurfaceSpec) { s.planes = s.planes[:1]; s.allocSize = s.planes[0].size }},
			{"three_planes", func(s *testSurfaceSpec) {
				uv := s.planes[1]
				third := uv
				third.offset = uv.offset + uv.size
				s.planes = append(s.planes, third)
				s.allocSize += third.size
			}},
			// Half the size rounded down: what a 17x9 surface must not be.
			{"chroma_floor", func(s *testSurfaceSpec) { s.planes[1].w, s.planes[1].h = s.w/2, s.h/2 }},
			{"chroma_full_size", func(s *testSurfaceSpec) {
				uv := &s.planes[1]
				uv.w, uv.h = s.w, s.h
				uv.bpr = (s.w*2 + 63) &^ 63
				uv.size = uv.bpr * uv.h
				s.allocSize = uv.offset + uv.size
			}},
			{"luma_smaller", func(s *testSurfaceSpec) { s.planes[0].w, s.planes[0].h = s.w-1, s.h-1 }},
			{"luma_two_bytes", func(s *testSurfaceSpec) {
				y := &s.planes[0]
				y.bpe = 2
				y.bpr = (s.w*2 + 63) &^ 63
				y.size = y.bpr * y.h
				s.planes[1].offset = y.size
				s.allocSize = y.size + s.planes[1].size
			}},
			{"chroma_one_byte", func(s *testSurfaceSpec) { s.planes[1].bpe = 1 }},
			{"chroma_four_bytes", func(s *testSurfaceSpec) {
				uv := &s.planes[1]
				uv.bpe = 4
				uv.bpr = (uv.w*4 + 63) &^ 63
				uv.size = uv.bpr * uv.h
				s.allocSize = uv.offset + uv.size
			}},
			{"luma_rows_short", func(s *testSurfaceSpec) { s.planes[0].bpr = s.w - 1 }},
			{"chroma_rows_short", func(s *testSurfaceSpec) { s.planes[1].bpr = s.planes[1].w*2 - 1 }},
			{"alloc_short", func(s *testSurfaceSpec) {
				s.planes[1].size /= 2
				s.allocSize = s.planes[1].offset + s.planes[1].size
			}},
		} {
			t.Run(fc.name+"_"+tc.name, func(t *testing.T) {
				spec := nv12TestSurfaceSpec(fc.pf, 17, 9)
				tc.spec(&spec)
				surf := createPlanarTestIOSurface(t, spec)
				if surf == 0 {
					t.Skip("IOSurface refuses this layout itself")
				}
				// IOSurface may have made the layout a valid one, as it rounds rows up: only one it
				// kept wrong is one to refuse.
				if _, err := readIOSurfaceNV12Info(surf).layout(uint64(g.MaxImageSize())); err == nil {
					t.Skip("IOSurface made the layout a valid one")
				}
				created++
				res, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, cb)
				if !errors.Is(err, ErrInvalidArgument) {
					t.Errorf("err = %v, want ErrInvalidArgument", err)
				}
				if res.Image != nil || res.UVImage != nil {
					t.Errorf("a refused import gave images: %+v", res)
					res.Dispose()
				}
				if ioSurfaceInUse(surf) {
					t.Error("a refused surface was left in use")
				}
			})
		}
	}
	if created == 0 {
		t.Error("IOSurface made no malformed NV12 surface at all: nothing was tested")
	}
	if len(g.liveExternal) != 0 || len(g.liveExternalBackings) != 0 {
		t.Errorf("refused imports left %d images and %d backings tracked", len(g.liveExternal), len(g.liveExternalBackings))
	}
	g.extDispatcher.Wait()
	if called.Load() {
		t.Fatal("onRelease must never be called when import fails")
	}
}

// TestExternalNV12SharedBackingLifetime checks that the two images of an NV12 surface share one
// backing: what one of them is used for keeps both textures, and the surface is let go of, and
// the callback called, exactly once, when both are disposed and the GPU is done.
func TestExternalNV12SharedBackingLifetime(t *testing.T) {
	const w, h = 17, 9

	type imported struct {
		surf     uintptr
		res      graphicsdriver.ExternalImageResult
		count    *atomic.Int32
		released chan struct{}
	}
	importNV12 := func(t *testing.T, g *Graphics) imported {
		t.Helper()
		surf := createNV12TestIOSurface(t, graphicsdriver.IOSurfacePixelFormatNV12Limited, w, h)
		fillNV12TestIOSurface(t, surf, w, h)
		im := imported{surf: surf, count: new(atomic.Int32), released: make(chan struct{}, 4)}
		res, err := g.NewExternalIOSurfaceImage(graphicsdriver.IOSurfaceDesc{Surface: surf}, func() {
			im.count.Add(1)
			im.released <- struct{}{}
		})
		if err != nil {
			t.Fatalf("NewExternalIOSurfaceImage: %v", err)
		}
		im.res = res
		return im
	}

	// Neither plane was read by a command buffer: the backing goes with the second Dispose, at
	// once, in either order.
	for _, uvFirst := range []bool{false, true} {
		name := "unused_y_then_uv"
		if uvFirst {
			name = "unused_uv_then_y"
		}
		t.Run(name, func(t *testing.T) {
			g := newClosableTestGraphics(t)
			im := importNV12(t, g)
			first, second := im.res.Image, im.res.UVImage
			if uvFirst {
				first, second = second, first
			}
			first.Dispose()
			first.Dispose()
			g.extDispatcher.Wait()
			if im.count.Load() != 0 || !ioSurfaceInUse(im.surf) {
				t.Fatalf("after one Dispose: onRelease count %d, in use %v, want 0 and true", im.count.Load(), ioSurfaceInUse(im.surf))
			}
			if len(g.liveExternal) != 1 || len(g.liveExternalBackings) != 1 {
				t.Fatalf("after one Dispose: %d images and %d backings tracked, want 1 and 1", len(g.liveExternal), len(g.liveExternalBackings))
			}
			second.Dispose()
			second.Dispose()
			first.Dispose()
			select {
			case <-im.released:
			case <-time.After(time.Second):
				t.Fatal("an unused NV12 image did not fire onRelease at its last Dispose")
			}
			g.extDispatcher.Wait()
			if im.count.Load() != 1 || ioSurfaceInUse(im.surf) {
				t.Fatalf("after both: onRelease count %d, in use %v, want 1 and false", im.count.Load(), ioSurfaceInUse(im.surf))
			}
			if len(g.liveExternal) != 0 || len(g.liveExternalBackings) != 0 || len(g.retiredExternal) != 0 {
				t.Fatal("a released NV12 image is still tracked")
			}
		})
	}

	// A draw read the planes: the backing waits for its command buffer, whichever plane is
	// disposed last and whether or not that one was itself bound.
	for _, tc := range []struct {
		name     string
		bindUV   bool
		lastIsUV bool
	}{
		{"used_both_y_last", true, false},
		{"used_both_uv_last", true, true},
		{"used_y_alone_uv_last", false, true},
		{"used_y_alone_y_last", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newClosableTestGraphics(t)
			im := importNV12(t, g)
			prog, sh := compileNV12PlanesShader(t, g)
			dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Dispose()

			// The command buffers stay in flight until the test lets them complete.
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
			drawn := im.res
			if !tc.bindUV {
				// Source 1 is another image: the chroma plane itself is never bound.
				other, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Dispose()
				drawn.UVImage = other
			}
			drawNV12Planes(t, g, dst, drawn, prog, sh, w, h)

			first, last := im.res.UVImage, im.res.Image
			if tc.lastIsUV {
				first, last = last, first
			}
			first.Dispose()
			if got := len(g.retiredExternal); got != 0 {
				t.Fatalf("%d backings retired with one plane left, want 0", got)
			}
			last.Dispose()
			last.Dispose()
			if got := len(g.retiredExternal); got != 1 {
				t.Fatalf("%d backings retired after both planes, want 1", got)
			}
			if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
				t.Fatal(err)
			}

			if err := g.PollExternalReleases(); err != nil {
				t.Fatalf("PollExternalReleases (in flight): %v", err)
			}
			g.extDispatcher.Wait()
			if im.count.Load() != 0 || !ioSurfaceInUse(im.surf) {
				t.Fatalf("in flight: onRelease count %d, in use %v, want 0 and true", im.count.Load(), ioSurfaceInUse(im.surf))
			}

			allowComplete.Store(true)
			waitExternalRelease(t, g, im.released)
			g.extDispatcher.Wait()
			if err := g.PollExternalReleases(); err != nil {
				t.Fatal(err)
			}
			g.extDispatcher.Wait()
			if im.count.Load() != 1 || ioSurfaceInUse(im.surf) {
				t.Fatalf("completed: onRelease count %d, in use %v, want 1 and false", im.count.Load(), ioSurfaceInUse(im.surf))
			}
			g.cbStatusFn = nil
		})
	}

	// Close releases each backing once: one with both planes live, one with a plane disposed, and
	// one retired, of which both are disposed.
	t.Run("close_drains_each_backing_once", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		live := importNV12(t, g)
		half := importNV12(t, g)
		retired := importNV12(t, g)

		prog, sh := compileNV12PlanesShader(t, g)
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		for _, im := range []imported{live, half, retired} {
			drawNV12Planes(t, g, dst, im.res, prog, sh, w, h)
		}
		half.res.UVImage.Dispose()
		retired.res.Dispose()
		if len(g.liveExternal) != 3 || len(g.liveExternalBackings) != 2 || len(g.retiredExternal) != 1 {
			t.Fatalf("tracked: %d images, %d backings, %d retired, want 3, 2, 1", len(g.liveExternal), len(g.liveExternalBackings), len(g.retiredExternal))
		}

		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// A Dispose after Close does nothing.
		live.res.Dispose()
		half.res.Dispose()
		retired.res.Dispose()
		if err := g.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		for _, im := range []imported{live, half, retired} {
			select {
			case <-im.released:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the callback of a backing Close released")
			}
		}
		g.extDispatcher.Wait()
		for name, im := range map[string]imported{"live": live, "half": half, "retired": retired} {
			if n := im.count.Load(); n != 1 {
				t.Errorf("%s: onRelease fired %d times, want 1", name, n)
			}
			if ioSurfaceInUse(im.surf) {
				t.Errorf("%s: surface still in use after Close", name)
			}
		}
	})

	// A plane that is disposed is unbound: the next draw with the other plane, and one with a
	// new import, binds what it is given.
	t.Run("redraw_after_one_plane_disposed", func(t *testing.T) {
		g := newClosableTestGraphics(t)
		a := importNV12(t, g)
		prog, sh := compileNV12PlanesShader(t, g)
		dst, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Dispose()

		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		drawNV12Planes(t, g, dst, a.res, prog, sh, w, h)
		a.res.UVImage.Dispose()
		b := importNV12(t, g)
		mixed := graphicsdriver.ExternalImageResult{Image: a.res.Image, UVImage: b.res.UVImage}
		drawNV12Planes(t, g, dst, mixed, prog, sh, w, h)
		got := readAll(t, dst, w, h, 4)
		a.res.Image.Dispose()
		b.res.Dispose()
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if want := nv12TestPlanePixels(w, h); !bytes.Equal(got, want) {
			t.Fatalf("redraw mismatch at (0,0): got %v want %v", got[:4], want[:4])
		}
		waitExternalRelease(t, g, a.released)
		waitExternalRelease(t, g, b.released)
		g.extDispatcher.Wait()
		if a.count.Load() != 1 || b.count.Load() != 1 {
			t.Fatalf("onRelease counts = %d, %d, want 1, 1", a.count.Load(), b.count.Load())
		}
		if ioSurfaceInUse(a.surf) || ioSurfaceInUse(b.surf) {
			t.Fatal("surfaces still in use after both were released")
		}
	})
}
