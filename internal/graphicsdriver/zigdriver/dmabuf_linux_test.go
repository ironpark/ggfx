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

//go:build linux && !android && (amd64 || arm64)

package zigdriver

import (
	"bytes"
	"errors"
	"image"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
	"golang.org/x/sys/unix"
)

// These tests import real DMA-BUFs, which the test makes from its own memory with udmabuf, and
// order the GPU's reads with fences it signals itself through sw_sync. Both need Linux with
// /dev/udmabuf, sw_sync needs root and debugfs too: see scripts/test-dmabuf-lima.sh. Where
// something is missing they are skipped, or fail with GGFX_DMABUF_STRICT=1.

const drmFormatModLinear = 0

func missingDMABuf(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("GGFX_DMABUF_STRICT") == "1" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

// dmaBuf is a buffer of a producer: an image in a DMA-BUF that the CPU writes.
type dmaBuf struct {
	fd                    int
	mem                   []byte
	width, height, stride int
	offset                int
}

func newDMABuf(t *testing.T, width, height int) *dmaBuf {
	t.Helper()
	// The padding of the rows and the offset are there for the import to get right.
	b := &dmaBuf{width: width, height: height, stride: (4*width+63)&^63 + 64, offset: 4096}
	page := os.Getpagesize()
	size := (b.offset + b.stride*height + page - 1) &^ (page - 1)

	memfd, err := unix.MemfdCreate("ggfx-test-dmabuf", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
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
	if b.mem, err = unix.Mmap(memfd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
		t.Fatalf("mmap: %v", err)
	}
	t.Cleanup(func() { _ = unix.Munmap(b.mem) })

	dev, err := unix.Open("/dev/udmabuf", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		missingDMABuf(t, "/dev/udmabuf: %v", err)
	}
	defer func() { _ = unix.Close(dev) }()
	create := struct {
		memfd, flags uint32
		offset, size uint64
	}{memfd: uint32(memfd), flags: 1 /* UDMABUF_FLAGS_CLOEXEC */, size: uint64(size)}
	const udmabufCreate = 0x40187542
	fd, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(dev), udmabufCreate, uintptr(unsafe.Pointer(&create)))
	if errno != 0 {
		missingDMABuf(t, "UDMABUF_CREATE: %v", errno)
	}
	b.fd = int(fd)
	t.Cleanup(func() { _ = unix.Close(b.fd) })
	return b
}

// fill writes the pixel at every position, and another value in the padding.
func (b *dmaBuf) fill(t *testing.T, pixel func(x, y int) [4]byte) {
	t.Helper()
	const (
		dmaBufSync = 0x40086200
		syncWrite  = 2
		syncEnd    = 4
	)
	flags := uint64(syncWrite)
	if err := ioctl(b.fd, dmaBufSync, unsafe.Pointer(&flags)); err != nil {
		t.Errorf("DMA_BUF_IOCTL_SYNC: %v", err)
	}
	for i := range b.mem {
		b.mem[i] = 0x5a
	}
	for y := range b.height {
		for x := range b.width {
			p := pixel(x, y)
			copy(b.mem[b.offset+y*b.stride+4*x:], p[:])
		}
	}
	flags = syncWrite | syncEnd
	if err := ioctl(b.fd, dmaBufSync, unsafe.Pointer(&flags)); err != nil {
		t.Errorf("DMA_BUF_IOCTL_SYNC end: %v", err)
	}
}

func solid(p [4]byte) func(x, y int) [4]byte { return func(int, int) [4]byte { return p } }

func (b *dmaBuf) desc(fourcc uint32) graphicsdriver.DMABufDesc {
	return graphicsdriver.DMABufDesc{
		Width: b.width, Height: b.height, FourCC: fourcc, SyncFileFD: -1,
		Planes: []graphicsdriver.DMABufPlane{{
			FD: b.fd, Stride: uint32(b.stride), Offset: uint32(b.offset), Modifier: drmFormatModLinear,
		}},
	}
}

// attachWriteFence makes the fence of syncFile an implicit fence of the buffer's writes, as a GPU
// driver does with implicit sync.
func (b *dmaBuf) attachWriteFence(t *testing.T, syncFile int) {
	t.Helper()
	const (
		importSyncFile = 0x40086203
		syncWrite      = 2
	)
	arg := struct {
		flags uint32
		fd    int32
	}{syncWrite, int32(syncFile)}
	if err := ioctl(b.fd, importSyncFile, unsafe.Pointer(&arg)); err != nil {
		missingDMABuf(t, "DMA_BUF_IOCTL_IMPORT_SYNC_FILE: %v", err)
	}
}

// softFence is a sync_file whose fence the test signals.
type softFence struct {
	timeline, fd int
	once         sync.Once
}

func newSoftFence(t *testing.T) *softFence {
	t.Helper()
	timeline, err := unix.Open("/sys/kernel/debug/sync/sw_sync", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		missingDMABuf(t, "sw_sync: %v", err)
	}
	create := struct {
		value uint32
		name  [32]byte
		fence int32
	}{value: 1}
	const swSyncCreateFence = 0xc0285700
	if err := ioctl(timeline, swSyncCreateFence, unsafe.Pointer(&create)); err != nil {
		_ = unix.Close(timeline)
		t.Fatalf("SW_SYNC_IOC_CREATE_FENCE: %v", err)
	}
	f := &softFence{timeline: timeline, fd: int(create.fence)}
	t.Cleanup(func() {
		// Signal before anything waits for the GPU for good.
		f.signal(t)
		_ = unix.Close(f.fd)
		_ = unix.Close(f.timeline)
	})
	return f
}

func (f *softFence) signal(t *testing.T) {
	f.once.Do(func() {
		inc := uint32(1)
		const swSyncInc = 0x40045701
		if err := ioctl(f.timeline, swSyncInc, unsafe.Pointer(&inc)); err != nil {
			t.Errorf("SW_SYNC_IOC_INC: %v", err)
		}
	})
}

// dmabufFixture draws an external image into dst.
type dmabufFixture struct {
	g             *Graphics
	sh            graphicsdriver.Shader
	dst           graphicsdriver.Image
	width, height int
}

func newDMABufFixture(t *testing.T, width, height int) *dmabufFixture {
	t.Helper()
	g := newTestGraphics(t, Options{Slots: 2})
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if g.Caps().Backend != BackendVulkan {
		missingDMABuf(t, "the backend is %v, not Vulkan", g.Caps().Backend)
	}
	info := g.QueryVulkanDRMInfo()
	if !info.Available {
		missingDMABuf(t, "the Vulkan device imports no DMA-BUF")
	}
	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	f := &dmabufFixture{g: g, width: width, height: height}
	if f.sh, err = g.NewShader(prog.Descriptor()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.sh.Dispose)
	if f.dst, err = g.NewImage(width, height, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.dst.Dispose)
	return f
}

// importBuf imports a buffer of one plane. Whichever export of the driver imports it, the
// result is one image of the size of the buffer.
func (f *dmabufFixture) importBuf(t *testing.T, desc graphicsdriver.DMABufDesc, onRelease func()) graphicsdriver.Image {
	t.Helper()
	res, err := f.g.NewExternalDMABufImage(desc, onRelease)
	if err != nil {
		t.Fatalf("NewExternalDMABufImage: %v", err)
	}
	want := graphicsdriver.ExternalImageResult{Image: res.Image, Width: desc.Width, Height: desc.Height}
	if res.Image == nil || res != want {
		t.Fatalf("NewExternalDMABufImage = %+v, want one image of %dx%d", res, desc.Width, desc.Height)
	}
	return res.Image
}

// draw submits a frame that copies src to dst.
func (f *dmabufFixture) draw(t *testing.T, src graphicsdriver.Image) {
	t.Helper()
	w, h := f.width, f.height
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, float32(w), float32(h), 0, 0, float32(w), float32(h), 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := f.g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	srcs := [graphics.ShaderSrcImageCount]graphicsdriver.Image{src}
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, w, h), IndexCount: len(is)}}
	// The textures of the driver's own images have a size rounded up, imported ones have not.
	dw, dh := graphics.InternalImageSize(w), graphics.InternalImageSize(h)
	if err := f.g.DrawTriangles(f.dst, srcs, f.sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		makeQuadTestUniforms(dw, dh, w, h, f.g.FlipsY()), graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
}

// checkDst waits for the GPU and compares dst.
func (f *dmabufFixture) checkDst(t *testing.T, want func(x, y int) [4]byte) {
	t.Helper()
	got := make([]byte, 4*f.width*f.height)
	if err := f.dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, f.width, f.height)}}); err != nil {
		t.Fatal(err)
	}
	for y := range f.height {
		for x := range f.width {
			w := want(x, y)
			if g := got[4*(y*f.width+x):][:4]; !bytes.Equal(g, w[:]) {
				t.Fatalf("pixel (%d, %d) = %v, want %v", x, y, g, w)
			}
		}
	}
}

func (f *dmabufFixture) waitReleased(t *testing.T, released func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if err := f.g.PollExternalReleases(); err != nil {
			t.Fatal(err)
		}
		f.g.waitExternalReleases()
		if released() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for onRelease")
		}
	}
}

func (f *dmabufFixture) dispose(t *testing.T, img graphicsdriver.Image) {
	t.Helper()
	img.Dispose()
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
}

func TestDMABufFormats(t *testing.T) {
	const w, h = 61, 33
	f := newDMABufFixture(t, w, h)
	buf := newDMABuf(t, w, h)
	// The bytes in memory, all different and different at every position.
	raw := func(x, y int) [4]byte { return [4]byte{byte(x), byte(64 + y), byte(128 + x), byte(200 + y)} }
	buf.fill(t, raw)

	for _, tt := range []struct {
		name   string
		fourcc uint32
		order  func(p [4]byte) [4]byte
	}{
		{"ARGB8888", graphicsdriver.DRMFormatARGB8888, func(p [4]byte) [4]byte { return [4]byte{p[2], p[1], p[0], p[3]} }},
		{"XRGB8888", graphicsdriver.DRMFormatXRGB8888, func(p [4]byte) [4]byte { return [4]byte{p[2], p[1], p[0], 0xff} }},
		{"ABGR8888", graphicsdriver.DRMFormatABGR8888, func(p [4]byte) [4]byte { return p }},
		{"XBGR8888", graphicsdriver.DRMFormatXBGR8888, func(p [4]byte) [4]byte { return [4]byte{p[0], p[1], p[2], 0xff} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			img := f.importBuf(t, buf.desc(tt.fourcc), nil)
			defer img.Dispose()
			f.draw(t, img)
			f.checkDst(t, func(x, y int) [4]byte { return tt.order(raw(x, y)) })
		})
	}
}

// Every frame acquires the buffer from its producer and gives it back, so a producer that writes it
// between the frames is seen.
func TestDMABufDrawnRepeatedly(t *testing.T) {
	const w, h = 16, 16
	f := newDMABufFixture(t, w, h)
	buf := newDMABuf(t, w, h)
	buf.fill(t, solid([4]byte{}))
	img := f.importBuf(t, buf.desc(graphicsdriver.DRMFormatABGR8888), nil)
	defer img.Dispose()
	for i := range 6 {
		p := [4]byte{byte(40 * i), byte(255 - 40*i), byte(i), 0xff}
		buf.fill(t, solid(p))
		f.draw(t, img)
		f.checkDst(t, solid(p))
	}
}

// The GPU reads what the producer writes until the fence signals, whether the fence is given to the
// import or is one of the buffer's own.
func TestDMABufWaitsForTheProducer(t *testing.T) {
	old, final := [4]byte{0xff, 0, 0, 0xff}, [4]byte{0, 0xff, 0, 0xff}
	for _, implicit := range []bool{false, true} {
		name := "sync_file"
		if implicit {
			name = "implicit"
		}
		t.Run(name, func(t *testing.T) {
			const w, h = 16, 16
			f := newDMABufFixture(t, w, h)
			buf := newDMABuf(t, w, h)
			buf.fill(t, solid(old))
			fence := newSoftFence(t)
			desc := buf.desc(graphicsdriver.DRMFormatABGR8888)
			if implicit {
				buf.attachWriteFence(t, fence.fd)
			} else {
				desc.SyncFileFD = fence.fd
			}

			released := false
			img := f.importBuf(t, desc, func() { released = true })
			done := make(chan struct{})
			go func() {
				defer close(done)
				// Long enough for a GPU that does not wait to have read the old pixels. The CPU
				// access is not bracketed by DMA_BUF_IOCTL_SYNC, which would wait for the
				// implicit fence itself.
				time.Sleep(200 * time.Millisecond)
				for y := range h {
					for x := range w {
						copy(buf.mem[buf.offset+y*buf.stride+4*x:], final[:])
					}
				}
				fence.signal(t)
			}()
			f.draw(t, img)
			f.dispose(t, img)
			select {
			case <-done:
				t.Error("the submission waited for the fence on the CPU")
			default:
				if err := f.g.PollExternalReleases(); err != nil {
					t.Fatal(err)
				}
				f.g.waitExternalReleases()
				if released {
					t.Error("onRelease was called before the GPU could read the buffer")
				}
			}
			f.checkDst(t, solid(final))
			<-done
			f.waitReleased(t, func() bool { return released })
		})
	}
}

// What QueryVulkanDRMInfo says of NV12 is what the import does with an NV12 buffer. A driver
// without the NV12 exports, a backend without an NV12 import and a device without NV12 all list
// no modifier and refuse the buffer, and go on importing buffers of one plane.
func TestDMABufNV12(t *testing.T) {
	const w, h = 64, 32
	f := newDMABufFixture(t, w, h)
	// The buffer has four bytes a pixel, more than the one and a half of NV12.
	buf := newDMABuf(t, w, h)
	buf.fill(t, solid([4]byte{0x80, 0x80, 0x80, 0x80}))
	desc := graphicsdriver.DMABufDesc{
		Width: w, Height: h, FourCC: graphicsdriver.DRMFormatNV12, SyncFileFD: -1,
		Planes: []graphicsdriver.DMABufPlane{
			{FD: buf.fd, Stride: w, Offset: uint32(buf.offset), Modifier: drmFormatModLinear},
			{FD: buf.fd, Stride: w, Offset: uint32(buf.offset + w*h), Modifier: drmFormatModLinear},
		},
	}

	info := f.g.QueryVulkanDRMInfo()
	mods, listed := info.Modifiers[graphicsdriver.DRMFormatNV12]
	if listed != slices.Contains(info.Formats, graphicsdriver.DRMFormatNV12) || listed != (len(mods) > 0) {
		t.Fatalf("NV12 in Formats %#x and its modifiers %#x disagree", info.Formats, mods)
	}
	if listed && (f.g.lib.fnImageImportDMABufNV12 == 0 || f.g.lib.fnVulkanDRMNV12Info == 0) {
		t.Fatal("NV12 is listed by a driver without the exports that import it")
	}
	before := openFDs(t)

	if !slices.Contains(mods, drmFormatModLinear) {
		t.Logf("the device imports no linear NV12 (modifiers %#x): the import is refused", mods)
		res, err := f.g.NewExternalDMABufImage(desc, func() { t.Error("onRelease of a refused import called") })
		if !errors.Is(err, ErrUnsupported) || res != (graphicsdriver.ExternalImageResult{}) {
			t.Fatalf("NewExternalDMABufImage of NV12 = %+v, %v, want ErrUnsupported", res, err)
		}
	} else {
		var released atomic.Int32
		res, err := f.g.NewExternalDMABufImage(desc, func() { released.Add(1) })
		if err != nil {
			t.Fatalf("NewExternalDMABufImage of NV12 with a listed modifier: %v", err)
		}
		if res.Image == nil || res.UVImage == nil || res.Width != w || res.Height != h || res.UVWidth != w/2 || res.UVHeight != h/2 {
			t.Fatalf("NewExternalDMABufImage of NV12 = %+v, want planes of %dx%d and %dx%d", res, w, h, w/2, h/2)
		}
		if err := graphicsdriver.ValidateYUVOptions(res.YUVMatrix, res.YUVRange); err != nil {
			t.Fatal(err)
		}
		// The buffer is released once, after both planes are disposed.
		f.dispose(t, res.UVImage)
		for range 3 {
			if err := f.g.PollExternalReleases(); err != nil {
				t.Fatal(err)
			}
		}
		f.g.waitExternalReleases()
		if released.Load() != 0 {
			t.Fatal("onRelease called while the Y plane lives")
		}
		f.dispose(t, res.Image)
		f.waitReleased(t, func() bool { return released.Load() > 0 })
		if n := released.Load(); n != 1 {
			t.Fatalf("onRelease called %d times, want 1", n)
		}
	}

	// A buffer of one plane is imported as before, under IDs the NV12 import left free.
	buf.fill(t, solid([4]byte{10, 20, 30, 0xff}))
	released := false
	img := f.importBuf(t, buf.desc(graphicsdriver.DRMFormatABGR8888), func() { released = true })
	f.draw(t, img)
	f.checkDst(t, solid([4]byte{10, 20, 30, 0xff}))
	f.dispose(t, img)
	f.waitReleased(t, func() bool { return released })
	if after := openFDs(t); after != before {
		t.Errorf("%d descriptors are open, want the %d of before", after, before)
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// The import takes no descriptor of the caller's, and leaves none of its own: neither when the image
// is drawn, nor when it is not, nor when the import is refused.
func TestDMABufLeavesNoDescriptor(t *testing.T) {
	const w, h = 16, 16
	f := newDMABufFixture(t, w, h)
	buf := newDMABuf(t, w, h)
	buf.fill(t, solid([4]byte{1, 2, 3, 4}))
	fence := newSoftFence(t)
	fence.signal(t)

	round := func() {
		for _, syncFile := range []int{-1, fence.fd} {
			desc := buf.desc(graphicsdriver.DRMFormatABGR8888)
			desc.SyncFileFD = syncFile
			for _, drawn := range []bool{true, false} {
				released := false
				img := f.importBuf(t, desc, func() { released = true })
				if drawn {
					f.draw(t, img)
				}
				f.dispose(t, img)
				f.waitReleased(t, func() bool { return released })
			}

			bad := desc
			bad.Planes = []graphicsdriver.DMABufPlane{desc.Planes[0]}
			bad.Planes[0].Modifier = 0x0100000000000001
			if _, err := importDMABuf(f.g, bad, nil); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("an import with a foreign modifier = %v, want ErrUnsupported", err)
			}
		}
	}
	round()
	before := openFDs(t)
	for range 8 {
		round()
	}
	if after := openFDs(t); after != before {
		t.Errorf("%d descriptors are open, want the %d of before", after, before)
	}
	for _, fd := range []int{buf.fd, fence.fd} {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
			t.Errorf("the caller's descriptor %d is closed: %v", fd, err)
		}
	}
}
