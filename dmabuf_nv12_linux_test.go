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

//go:build linux && ggfxzig

package ggfx_test

import (
	"image"
	"math"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/host"
	"github.com/ironpark/ggfx/internal/render"
)

// These tests import real NV12 DMA-BUFs, which the test makes from its own memory with udmabuf.
// They need the Zig driver's Vulkan backend on a device that imports NV12, and a Linux with
// /dev/udmabuf that the test may open (lavapipe offers the import only to who may). Where
// something is missing they are skipped, or fail with GGFX_DMABUF_STRICT=1.

const (
	testDRMFormatNV12       uint32 = 0x3231564e
	testDRMFormatModLinear  uint64 = 0
	testDRMFormatModInvalid uint64 = 0x00ffffffffffffff
)

func missingNV12DMABuf(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("GGFX_DMABUF_STRICT") == "1" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// requireNV12DMABuf returns the modifiers the device imports NV12 with, or skips the test.
func requireNV12DMABuf(t *testing.T) []uint64 {
	t.Helper()
	info := host.QueryVulkanDRMInfo()
	if !info.Available {
		missingNV12DMABuf(t, "the active driver (%v) imports no DMA-BUF", host.CurrentDriver().Library)
	}
	if !slices.Contains(info.Formats, testDRMFormatNV12) {
		missingNV12DMABuf(t, "the Vulkan device imports no NV12 DMA-BUF: formats %#x", info.Formats)
	}
	return info.Modifiers[testDRMFormatNV12]
}

func TestDMABufNV12QueryVulkanDRMInfo(t *testing.T) {
	info := host.QueryVulkanDRMInfo()
	if !info.Available {
		missingNV12DMABuf(t, "the active driver (%v) imports no DMA-BUF", host.CurrentDriver().Library)
	}

	// Every format is listed once, with the modifiers it can be imported with, each once and
	// none of them the implicit one.
	seen := map[uint32]bool{}
	for _, f := range info.Formats {
		if seen[f] {
			t.Errorf("Formats lists %#08x twice: %#x", f, info.Formats)
		}
		seen[f] = true
		mods := info.Modifiers[f]
		if len(mods) == 0 {
			t.Errorf("Formats lists %#08x, which has no modifier", f)
		}
		seenMod := map[uint64]bool{}
		for _, m := range mods {
			if seenMod[m] {
				t.Errorf("Modifiers[%#08x] lists %#x twice: %#x", f, m, mods)
			}
			seenMod[m] = true
			if m == testDRMFormatModInvalid {
				t.Errorf("Modifiers[%#08x] lists DRM_FORMAT_MOD_INVALID", f)
			}
		}
	}
	for f, mods := range info.Modifiers {
		if !seen[f] && len(mods) > 0 {
			t.Errorf("Modifiers has %#08x, which Formats %#x does not list", f, info.Formats)
		}
	}

	if !seen[testDRMFormatNV12] {
		missingNV12DMABuf(t, "the Vulkan device imports no NV12 DMA-BUF: formats %#x", info.Formats)
	}
	t.Logf("NV12 modifiers: %#x", info.Modifiers[testDRMFormatNV12])
}

// nv12TestPlane is one plane of a frame: where it is in a DMA-BUF, and that buffer's memory.
type nv12TestPlane struct {
	fd             int
	mem            []byte
	offset, stride int
}

// nv12TestBuffer is a frame of a producer: an NV12 image in one DMA-BUF or two, which the CPU
// writes.
type nv12TestBuffer struct {
	width, height int
	y, uv         nv12TestPlane
}

// newTestUDMABuf makes a DMA-BUF of size bytes, which is a multiple of the page size, and maps
// its memory.
func newTestUDMABuf(t *testing.T, size int) (fd int, mem []byte) {
	t.Helper()
	memfd, err := unix.MemfdCreate("ggfx-test-nv12-dmabuf", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	defer func() { _ = unix.Close(memfd) }()
	if err := unix.Ftruncate(memfd, int64(size)); err != nil {
		t.Fatalf("ftruncate: %v", err)
	}
	if _, err := unix.FcntlInt(uintptr(memfd), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK); err != nil {
		t.Fatalf("F_ADD_SEALS: %v", err)
	}
	if mem, err = unix.Mmap(memfd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { _ = unix.Munmap(mem) })

	dev, err := unix.Open("/dev/udmabuf", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		missingNV12DMABuf(t, "/dev/udmabuf: %v", err)
	}
	defer func() { _ = unix.Close(dev) }()
	create := struct {
		memfd, flags uint32
		offset, size uint64
	}{memfd: uint32(memfd), flags: 1 /* UDMABUF_FLAGS_CLOEXEC */, size: uint64(size)}
	const udmabufCreate = 0x40187542
	r, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(dev), udmabufCreate, uintptr(unsafe.Pointer(&create)))
	if errno != 0 {
		missingNV12DMABuf(t, "UDMABUF_CREATE: %v", errno)
	}
	fd = int(r)
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd, mem
}

// newNV12TestBuffer makes a frame with both planes in one DMA-BUF, or each in one of its own
// (disjoint). The rows are padded, differently for each plane, and the planes do not start at
// the start of their buffers: all of that is there for the import to get right.
func newNV12TestBuffer(t *testing.T, width, height int, disjoint bool) *nv12TestBuffer {
	t.Helper()
	page := os.Getpagesize()
	pages := func(n int) int { return (n + page - 1) &^ (page - 1) }
	b := &nv12TestBuffer{width: width, height: height}
	b.y.stride = (width+63)&^63 + 64
	b.uv.stride = (width+63)&^63 + 128
	if disjoint {
		b.y.offset = page
		b.y.fd, b.y.mem = newTestUDMABuf(t, pages(b.y.offset+b.y.stride*height))
		b.uv.offset = 2 * page
		b.uv.fd, b.uv.mem = newTestUDMABuf(t, pages(b.uv.offset+b.uv.stride*height/2))
		return b
	}
	b.y.offset = page
	b.uv.offset = pages(b.y.offset+b.y.stride*height) + page
	b.y.fd, b.y.mem = newTestUDMABuf(t, pages(b.uv.offset+b.uv.stride*height/2))
	b.uv.fd, b.uv.mem = b.y.fd, b.y.mem
	return b
}

func (b *nv12TestBuffer) sync(t *testing.T, flags uint64) {
	t.Helper()
	const dmaBufSync = 0x40086200
	fds := []int{b.y.fd}
	if b.uv.fd != b.y.fd {
		fds = append(fds, b.uv.fd)
	}
	for _, fd := range fds {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), dmaBufSync, uintptr(unsafe.Pointer(&flags))); errno != 0 {
			t.Errorf("DMA_BUF_IOCTL_SYNC(%#x): %v", flags, errno)
		}
	}
}

// fill writes the Y, Cb and Cr of every pixel, and another value in the padding. The chroma of
// a 2x2 block of pixels is that of its top left one.
func (b *nv12TestBuffer) fill(t *testing.T, ycbcr func(x, y int) [3]byte) {
	t.Helper()
	const (
		syncWrite = 2
		syncEnd   = 4
	)
	b.sync(t, syncWrite)
	for i := range b.y.mem {
		b.y.mem[i] = 0x5a
	}
	for i := range b.uv.mem {
		b.uv.mem[i] = 0x5a
	}
	for y := range b.height {
		for x := range b.width {
			b.y.mem[b.y.offset+y*b.y.stride+x] = ycbcr(x, y)[0]
		}
	}
	for y := range b.height / 2 {
		for x := range b.width / 2 {
			c := ycbcr(2*x, 2*y)
			b.uv.mem[b.uv.offset+y*b.uv.stride+2*x] = c[1]
			b.uv.mem[b.uv.offset+y*b.uv.stride+2*x+1] = c[2]
		}
	}
	b.sync(t, syncWrite|syncEnd)
}

func (b *nv12TestBuffer) desc(uvFD int, m ggfx.YUVMatrix, r ggfx.YUVRange) ggfx.DMABufDesc {
	return ggfx.DMABufDesc{
		Width:  b.width,
		Height: b.height,
		FourCC: testDRMFormatNV12,
		Planes: []ggfx.DMABufPlane{
			{FD: b.y.fd, Stride: uint32(b.y.stride), Offset: uint32(b.y.offset), Modifier: testDRMFormatModLinear},
			{FD: uvFD, Stride: uint32(b.uv.stride), Offset: uint32(b.uv.offset), Modifier: testDRMFormatModLinear},
		},
		YUVMatrix: m,
		YUVRange:  r,
	}
}

// nv12TestQuadrants is a frame of four areas of one color each, so that what a pixel away from
// their borders converts to does not depend on how the chroma is filtered. shift turns them.
func nv12TestQuadrants(width, height, shift int) func(x, y int) [3]byte {
	colors := [4][3]byte{
		{81, 90, 240},   // red
		{145, 54, 34},   // green
		{41, 240, 110},  // blue
		{180, 128, 128}, // gray
	}
	return func(x, y int) [3]byte {
		q := 0
		if x >= width/2 {
			q++
		}
		if y >= height/2 {
			q += 2
		}
		return colors[(q+shift)%4]
	}
}

// testNV12ToRGB is the conversion the image is drawn with, in floating point: the zero values
// are BT.709 and limited range.
func testNV12ToRGB(c [3]byte, m ggfx.YUVMatrix, r ggfx.YUVRange) [3]byte {
	kr, kb := 0.2126, 0.0722
	switch m {
	case ggfx.YUVMatrixBT601:
		kr, kb = 0.299, 0.114
	case ggfx.YUVMatrixBT2020:
		kr, kb = 0.2627, 0.0593
	}
	kg := 1 - kr - kb
	yn, cb, cr := (float64(c[0])-16)/219, (float64(c[1])-128)/224, (float64(c[2])-128)/224
	if r == ggfx.YUVRangeFull {
		yn, cb, cr = float64(c[0])/255, (float64(c[1])-128)/255, (float64(c[2])-128)/255
	}
	red := yn + 2*(1-kr)*cr
	blue := yn + 2*(1-kb)*cb
	green := (yn - kr*red - kb*blue) / kg
	to8 := func(v float64) byte { return byte(math.Round(255 * min(max(v, 0), 1))) }
	return [3]byte{to8(red), to8(green), to8(blue)}
}

// checkNV12Pixels compares RGBA pixels with what the frame converts to. The pixels next to the
// borders of the areas are not compared.
func checkNV12Pixels(t *testing.T, label string, pix []byte, width, height int, ycbcr func(x, y int) [3]byte, m ggfx.YUVMatrix, r ggfx.YUVRange) {
	t.Helper()
	const margin, delta = 2, 2
	near := func(v, border int) bool { return v >= border-margin && v < border+margin }
	bad := 0
	for y := range height {
		for x := range width {
			if near(x, width/2) || near(y, height/2) {
				continue
			}
			want := testNV12ToRGB(ycbcr(x, y), m, r)
			got := pix[4*(y*width+x):][:4]
			ok := got[3] == 0xff
			for i := range 3 {
				if d := int(got[i]) - int(want[i]); d < -delta || d > delta {
					ok = false
				}
			}
			if !ok {
				if bad < 4 {
					t.Errorf("%s: pixel (%d,%d) = %v, want %v with alpha 255", label, x, y, got, want)
				}
				bad++
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%s: %d pixels differ", label, bad)
	}
}

func fdIsOpen(fd int) bool {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return err == nil
}

// testDMABufNV12 imports the frame, draws and reads it while its producer rewrites it, and
// waits for it to be given back.
func testDMABufNV12(t *testing.T, buf *nv12TestBuffer, uvFD int, m ggfx.YUVMatrix, r ggfx.YUVRange) {
	t.Helper()
	w, h := buf.width, buf.height
	frame := nv12TestQuadrants(w, h, 0)
	buf.fill(t, frame)

	var releases atomic.Int32
	released := make(chan struct{}, 4)
	img, err := ggfx.NewExternalDMABufImage(buf.desc(uvFD, m, r), func() {
		releases.Add(1)
		released <- struct{}{}
	})
	if err != nil {
		t.Fatalf("NewExternalDMABufImage: %v", err)
	}
	deallocated := false
	defer func() {
		if !deallocated {
			img.Deallocate()
		}
	}()
	if got := img.Bounds(); got != image.Rect(0, 0, w, h) {
		t.Fatalf("Bounds() = %v, want %v", got, image.Rect(0, 0, w, h))
	}
	// The descriptors stay the caller's.
	for _, fd := range []int{buf.y.fd, uvFD} {
		if !fdIsOpen(fd) {
			t.Fatalf("the import closed descriptor %d", fd)
		}
	}

	dst := ggfx.NewImage(w, h)
	defer dst.Deallocate()
	op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy}
	pix := make([]byte, 4*w*h)

	dst.DrawImage(img, op)
	dst.ReadPixels(pix)
	checkNV12Pixels(t, "drawn", pix, w, h, frame, m, r)

	// Reading the image itself converts it as drawing it does.
	clear(pix)
	img.ReadPixels(pix)
	checkNV12Pixels(t, "read", pix, w, h, frame, m, r)

	// Nothing was copied at the import: what the producer writes next is what is drawn next.
	for shift := 1; shift <= 3; shift++ {
		frame = nv12TestQuadrants(w, h, shift)
		buf.fill(t, frame)
		dst.Clear()
		dst.DrawImage(img, op)
		clear(pix)
		dst.ReadPixels(pix)
		checkNV12Pixels(t, "redrawn", pix, w, h, frame, m, r)
	}

	if n := releases.Load(); n != 0 {
		t.Fatalf("onRelease ran %d times before Deallocate", n)
	}
	img.Deallocate()
	deallocated = true

	// End the frame the tests run in, so that the disposal is submitted and the release is seen.
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame: %v", err)
		}
	}()
	if _, err := host.Flush(false); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for onRelease after Deallocate")
	}
	// Both planes are one buffer, which is given back once.
	time.Sleep(50 * time.Millisecond)
	if n := releases.Load(); n != 1 {
		t.Fatalf("onRelease ran %d times, want 1", n)
	}
	for _, fd := range []int{buf.y.fd, uvFD} {
		if !fdIsOpen(fd) {
			t.Fatalf("descriptor %d was closed by the time of the release", fd)
		}
	}
}

func requireNV12Linear(t *testing.T) {
	t.Helper()
	if mods := requireNV12DMABuf(t); !slices.Contains(mods, testDRMFormatModLinear) {
		missingNV12DMABuf(t, "the Vulkan device imports no linear NV12 DMA-BUF: modifiers %#x", mods)
	}
}

// Both planes in one DMA-BUF, as a video decoder gives them.
func TestDMABufNV12SingleFD(t *testing.T) {
	requireNV12Linear(t)
	const w, h = 64, 36

	t.Run("OneDescriptor", func(t *testing.T) {
		buf := newNV12TestBuffer(t, w, h, false)
		testDMABufNV12(t, buf, buf.uv.fd, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault)
	})
	// One buffer all the same, though each plane comes with a descriptor of its own.
	t.Run("TwoDescriptorsOfOneBuffer", func(t *testing.T) {
		buf := newNV12TestBuffer(t, w, h, false)
		dup, err := unix.FcntlInt(uintptr(buf.uv.fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("F_DUPFD_CLOEXEC: %v", err)
		}
		defer func() { _ = unix.Close(dup) }()
		testDMABufNV12(t, buf, dup, ggfx.YUVMatrixBT709, ggfx.YUVRangeLimited)
	})
	t.Run("BT601Full", func(t *testing.T) {
		buf := newNV12TestBuffer(t, w, h, false)
		testDMABufNV12(t, buf, buf.uv.fd, ggfx.YUVMatrixBT601, ggfx.YUVRangeFull)
	})
}

// Each plane in a DMA-BUF of its own, as a camera may give them.
func TestDMABufNV12DisjointFDs(t *testing.T) {
	requireNV12Linear(t)
	const w, h = 64, 36

	t.Run("Default", func(t *testing.T) {
		buf := newNV12TestBuffer(t, w, h, true)
		testDMABufNV12(t, buf, buf.uv.fd, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault)
	})
	t.Run("BT2020Limited", func(t *testing.T) {
		buf := newNV12TestBuffer(t, w, h, true)
		testDMABufNV12(t, buf, buf.uv.fd, ggfx.YUVMatrixBT2020, ggfx.YUVRangeLimited)
	})
}

// A frame that cannot be imported is an error, and what was given with it stays the caller's.
func TestDMABufNV12Rejected(t *testing.T) {
	requireNV12Linear(t)
	const w, h = 64, 36
	buf := newNV12TestBuffer(t, w, h, false)
	buf.fill(t, nv12TestQuadrants(w, h, 0))

	for _, tt := range []struct {
		name string
		edit func(d *ggfx.DMABufDesc)
	}{
		{"OddWidth", func(d *ggfx.DMABufDesc) { d.Width-- }},
		{"OddHeight", func(d *ggfx.DMABufDesc) { d.Height-- }},
		{"OnePlane", func(d *ggfx.DMABufDesc) { d.Planes = d.Planes[:1] }},
		{"ThreePlanes", func(d *ggfx.DMABufDesc) { d.Planes = append(d.Planes, d.Planes[1]) }},
		{"ImplicitModifier", func(d *ggfx.DMABufDesc) {
			d.Planes[0].Modifier = testDRMFormatModInvalid
			d.Planes[1].Modifier = testDRMFormatModInvalid
		}},
		{"MixedModifiers", func(d *ggfx.DMABufDesc) { d.Planes[1].Modifier = 1 }},
		{"ShortStride", func(d *ggfx.DMABufDesc) { d.Planes[1].Stride = uint32(w - 2) }},
		{"BadDescriptor", func(d *ggfx.DMABufDesc) { d.Planes[1].FD = -1 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := buf.desc(buf.uv.fd, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault)
			tt.edit(&d)
			var releases atomic.Int32
			img, err := ggfx.NewExternalDMABufImage(d, func() { releases.Add(1) })
			if err == nil {
				img.Deallocate()
				t.Fatal("NewExternalDMABufImage succeeded")
			}
			if img != nil {
				t.Errorf("NewExternalDMABufImage returned an image with error %v", err)
			}
			if n := releases.Load(); n != 0 {
				t.Errorf("onRelease ran %d times for an import that failed", n)
			}
			if !fdIsOpen(buf.y.fd) {
				t.Fatal("the failed import closed the buffer's descriptor")
			}
		})
	}

	// The buffer is as importable as before.
	testDMABufNV12(t, buf, buf.uv.fd, ggfx.YUVMatrixDefault, ggfx.YUVRangeDefault)
}
