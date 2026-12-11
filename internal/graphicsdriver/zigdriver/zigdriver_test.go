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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"bytes"
	"errors"
	"image"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/drivertest"
	"github.com/ironpark/ggfx/internal/shader"
)

var resolvedTestLibPath string

func TestMain(m *testing.M) {
	resolvedTestLibPath = findTestDriverLib()
	os.Exit(m.Run())
}

// findTestDriverLib returns the library the tests load: GGFX_DRIVER_LIB, else the one embedded
// in the test binary (for which the path is empty), else the one in zig/zig-out.
func findTestDriverLib() string {
	if env := os.Getenv("GGFX_DRIVER_LIB"); env != "" {
		return env
	}
	if HasEmbeddedLibrary() {
		return ""
	}
	sub := "lib"
	if runtime.GOOS == "windows" {
		sub = "bin"
	}
	cand := filepath.Join("..", "..", "..", "zig", "zig-out", sub, libFileName())
	if abs, err := filepath.Abs(cand); err == nil {
		if _, err := os.Stat(abs); err == nil {
			return abs
		}
	}
	return ""
}

func newTestGraphics(t *testing.T, opts Options) *Graphics {
	t.Helper()
	if opts.LibPath == "" {
		if resolvedTestLibPath == "" && !HasEmbeddedLibrary() {
			if os.Getenv("GGFX_DRIVER_STRICT") == "1" {
				t.Fatalf("zig driver shared library not found (GGFX_DRIVER_STRICT=1)")
			}
			t.Skip("zig driver shared library not found (set GGFX_DRIVER_LIB or build zig/zig-out)")
		}
		opts.LibPath = resolvedTestLibPath
	}
	g, err := NewGraphics(opts)
	if err != nil {
		if errors.Is(err, ErrBackendUnavailable) && os.Getenv("GGFX_DRIVER_STRICT") != "1" {
			t.Skipf("zig driver backend unavailable: %v", err)
		}
		t.Fatalf("NewGraphics: %v", err)
	}
	return g
}

func TestDriverConformance(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	if !DeviceCreated() {
		t.Fatalf("DeviceCreated() = false after NewGraphics")
	}

	caps := g.Caps()
	drivertest.RunSuite(t, g, drivertest.Options{
		CheckDrawPixels: caps.Backend != BackendNull,
	})

	// Flush any deferred disposals and verify zero live resources before Close.
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatalf("DebugStats: %v", err)
	}
	if st.LiveImages != 0 || st.LiveShaders != 0 || st.LiveSurfaces != 0 {
		t.Fatalf("unexpected live handles after conformance suite: %+v", st)
	}

	if err := g.Close(); err != nil {
		t.Fatalf("Close (leak check): %v", err)
	}
}

func TestStateCacheBindsSkipped(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 3})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}

	src, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Dispose()

	dst, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Dispose()

	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}

	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000 // projection[0] = 1.0
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: len(is)}}
	vers := graphicsdriver.UniformVersions{Internal: 1001, User: 2002}

	for range 5 {
		if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, vers); err != nil {
			t.Fatal(err)
		}
	}

	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Draws < 5 {
		t.Fatalf("Draws = %d, want >= 5", st.Draws)
	}
	if st.BindsSkipped == 0 {
		t.Fatalf("BindsSkipped = 0 after 5 identical draws, want > 0")
	}
}

func TestPayloadOverflowAutoFlush(t *testing.T) {
	g := newTestGraphics(t, Options{})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	// Cap payload arena to 512 bytes so multiple writes trigger intermediate flushes.
	for i := range g.ring.n {
		g.ring.slots[i].maxPayload = 512
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Dispose()

	// Write 4 stripes of 16x4 = 256 bytes each (1024 bytes total > 512 byte slot limit).
	want := make([]byte, 4*16*16)
	for i := range want {
		want[i] = byte((i*29 + 11) & 0xff)
	}
	for row := 0; row < 16; row += 4 {
		stripe := want[row*16*4 : (row+4)*16*4]
		if err := img.WritePixels([]graphicsdriver.PixelsArgs{
			{Pixels: stripe, Region: image.Rect(0, row, 16, row+4)},
		}); err != nil {
			t.Fatalf("WritePixels row=%d: %v", row, err)
		}
	}

	stMid, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if stMid.Submits == 0 {
		t.Fatalf("expected at least one automatic intermediate submit, got Submits=0")
	}

	got := make([]byte, len(want))
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: got, Region: image.Rect(0, 0, 16, 16)},
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pixel readback mismatch after auto-flushed writes")
	}

	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
}

func TestSurfaceLifecycleNullBackend(t *testing.T) {
	g := newTestGraphics(t, Options{})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if g.Caps().Backend != BackendNull {
		t.Skip("surface handle smoke test uses synthetic handles on null backend only")
	}

	surf, err := g.NewSurface(graphicsdriver.SurfaceDescriptor{
		Kind:   graphicsdriver.SurfaceKindNSView,
		NSView: graphicsdriver.NSView(0x1234),
	})
	if err != nil {
		t.Fatalf("NewSurface: %v", err)
	}
	s := surf.(*Surface)
	if s.id == 0 {
		t.Fatalf("NewSurface returned zero handle")
	}
	s.SetWindowState(true, false, false)
	if s.Kept() {
		t.Fatalf("Kept() = true before first present, want false")
	}
	_ = s.Readable()
	_ = s.FlipsY()
	s.SetDamage([]image.Rectangle{image.Rect(0, 0, 10, 10)})

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	screen, err := s.NewScreenImage(32, 24)
	if err != nil {
		t.Fatal(err)
	}

	// Screen images reject WritePixels and ReadPixels.
	if err := screen.WritePixels([]graphicsdriver.PixelsArgs{
		{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)},
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WritePixels on screen image = %v, want ErrInvalidArgument", err)
	}
	if err := screen.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: make([]byte, 4), Region: image.Rect(0, 0, 1, 1)},
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ReadPixels on screen image = %v, want ErrInvalidArgument", err)
	}

	// Draw to screen image so Present marks the surface kept, then test ResetKept.
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 32, 24, 0, 0, 32, 24, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	uniforms := drivertest.MakeInternalUniforms(prog, 32, 24, s.FlipsY())
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 32, 24), IndexCount: len(is)}}
	if err := g.DrawTriangles(screen, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}

	if err := g.End(graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if !s.Kept() {
		t.Fatalf("Kept() = false after drawing and FlushModePresent, want true")
	}
	s.ResetKept()
	if s.Kept() {
		t.Fatalf("Kept() = true after ResetKept(), want false")
	}

	// Dispose screen image, shader, and surface, then flush.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	sh.Dispose()
	screen.Dispose()
	s.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveSurfaces != 0 || st.LiveImages != 0 || st.LiveShaders != 0 {
		t.Fatalf("live resources remained after surface disposal: %+v", st)
	}
}

func TestErrorPaths(t *testing.T) {
	t.Run("MissingLibrary", func(t *testing.T) {
		_, err := NewGraphics(Options{LibPath: filepath.Join(t.TempDir(), "does_not_exist_driver.lib")})
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("NewGraphics(missing) = %v, want ErrBackendUnavailable", err)
		}
	})

	g := newTestGraphics(t, Options{})
	defer func() {
		_ = g.Close()
	}()

	t.Run("DeviceCreateABIMismatch", func(t *testing.T) {
		badOpts := DeviceOptions{
			StructSize: uint32(unsafe.Sizeof(DeviceOptions{})),
			ABIVersion: DriverABIVersion + 99,
			Backend:    BackendAuto,
		}
		var dev uintptr
		var caps DriverCaps
		var errBuf [256]byte
		st := g.lib.deviceCreate(&badOpts, &dev, &caps, &errBuf[0], uintptr(len(errBuf)))
		err := statusToError("device_create", st, errBuf[:])
		if !errors.Is(err, ErrABIMismatch) {
			t.Fatalf("deviceCreate with wrong ABI = %v, want ErrABIMismatch", err)
		}
	})

	t.Run("MalformedBatch", func(t *testing.T) {
		badBatch := Batch{
			StructSize: 12, // wrong struct_size
		}
		var res SubmitResult
		var errBuf [256]byte
		st := g.lib.submit(g.dev, &badBatch, FlushIntermediate, &res, &errBuf[0], uintptr(len(errBuf)))
		err := statusToError("submit", st, errBuf[:])
		if !errors.Is(err, ErrMalformedBatch) {
			t.Fatalf("submit malformed struct_size = %v, want ErrMalformedBatch", err)
		}

		// Unknown opcode in valid-sized batch.
		var bogusCmd [2]uint64
		*(*CmdHeader)(unsafe.Pointer(&bogusCmd[0])) = CmdHeader{Op: 250, Size: 16}
		badOpBatch := Batch{
			StructSize: uint32(unsafe.Sizeof(Batch{})),
			CmdCount:   1,
			Cmds:       uintptr(unsafe.Pointer(&bogusCmd[0])),
			CmdsLen:    16,
		}
		errBuf[0] = 0
		st = g.lib.submit(g.dev, &badOpBatch, FlushIntermediate, &res, &errBuf[0], uintptr(len(errBuf)))
		err = statusToError("submit", st, errBuf[:])
		if !errors.Is(err, ErrMalformedBatch) {
			t.Fatalf("submit unknown opcode = %v, want ErrMalformedBatch", err)
		}
	})

	t.Run("MainThreadRunnerAndFinishForcedFrame", func(t *testing.T) {
		g.SetMainThreadRunner(func(fn func()) { fn() })
		if err := g.FinishForcedFrame(); err != nil {
			t.Fatalf("FinishForcedFrame: %v", err)
		}
		g.SetMainThreadRunner(nil)
	})

	t.Run("InvalidUniformLength", func(t *testing.T) {
		prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		img, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer img.Dispose()
		sh, err := g.NewShader(prog.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer sh.Dispose()

		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}
		err = g.DrawTriangles(img, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, make([]uint32, 10), graphicsdriver.UniformVersions{Internal: 1})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("DrawTriangles bad uniforms len = %v, want ErrInvalidArgument", err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ClosedDevice", func(t *testing.T) {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := g.Begin(); !errors.Is(err, ErrClosed) {
			t.Fatalf("Begin after Close = %v, want ErrClosed", err)
		}
		if _, err := g.DebugStats(); !errors.Is(err, ErrClosed) {
			t.Fatalf("DebugStats after Close = %v, want ErrClosed", err)
		}
		// Double close is a no-op.
		if err := g.Close(); err != nil {
			t.Fatalf("second Close = %v, want nil", err)
		}
	})
}

// TestShaderDisposeAndNewInSameBatch verifies that disposing a shader and creating
// a new shader within the same unsubmitted batch never collides on shader IDs:
// disposed IDs remain pending in shaderIDs until the batch carrying OP_DISPOSE_SHADER
// has been submitted, and are reused on subsequent batches.
func TestShaderDisposeAndNewInSameBatch(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader s1: %v", err)
	}
	id1 := s1.(*Shader).id

	// Queue disposal of s1 in this batch, then synchronously create s2 before End().
	s1.Dispose()
	s2, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader s2 in same batch after Dispose: %v", err)
	}
	id2 := s2.(*Shader).id
	if id2 == id1 {
		t.Fatalf("shader ID %d reused before pending OP_DISPOSE_SHADER was submitted", id1)
	}

	// Draw using s2 within the same batch to verify s2 is valid.
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: len(is)}}
	if err := g.DrawTriangles(dst, srcs, s2, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles with s2: %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End batch 1: %v", err)
	}

	// After submission, s1 has been disposed on the native side while s2 remains live.
	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveShaders != 1 {
		t.Fatalf("LiveShaders after batch 1 = %d, want 1", st.LiveShaders)
	}

	// On the next batch, id1 should now be released for reuse.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	s3, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader s3: %v", err)
	}
	if got := s3.(*Shader).id; got != id1 {
		t.Fatalf("s3 ID = %d, want reused id1=%d after batch submission", got, id1)
	}
	s2.Dispose()
	s3.Dispose()
	src.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End batch 2: %v", err)
	}

	st, err = g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveShaders != 0 || st.LiveImages != 0 {
		t.Fatalf("unexpected live handles after cleanup: %+v", st)
	}
}

// TestSubmitAllocs verifies that steady-state frame submission (both empty and
// Begin/SetVertices/DrawTriangles/End) performs zero Go heap allocations.
func TestSubmitAllocs(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Dispose()
	dst, err := g.NewImage(32, 32, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Dispose()
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 32, 32), IndexCount: len(is)}}
	vers := graphicsdriver.UniformVersions{Internal: 1, User: 1}

	drawFrame := func() {
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.SetVertices(vs, is); err != nil {
			t.Fatal(err)
		}
		if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, uniforms, vers); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	}

	// Warm up every ring slot and pooled syscall argument buffer before measuring.
	for range 4 {
		drawFrame()
	}

	if allocs := testing.AllocsPerRun(100, drawFrame); allocs != 0 {
		t.Fatalf("steady-state Begin/SetVertices/DrawTriangles/End allocs/run = %.2f, want 0", allocs)
	}

	emptyFrame := func() {
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	}
	if allocs := testing.AllocsPerRun(100, emptyFrame); allocs != 0 {
		t.Fatalf("steady-state empty Begin/End allocs/run = %.2f, want 0", allocs)
	}
}

// TestNonPOTImageInternalBounds verifies that WritePixels and ReadPixels on a non-POT
// image allow accessing the internal padded region [0..InternalImageSize] while still
// rejecting regions outside internal bounds.
func TestNonPOTImageInternalBounds(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	const logicalW, logicalH = 5, 5
	iw := graphics.InternalImageSize(logicalW)
	ih := graphics.InternalImageSize(logicalH)
	if iw <= logicalW || ih <= logicalH {
		t.Fatalf("expected InternalImageSize(%d) > %d, got %dx%d", logicalW, logicalW, iw, ih)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(logicalW, logicalH, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage(%d,%d): %v", logicalW, logicalH, err)
	}
	defer img.Dispose()

	// Region outside logical 5x5 but inside internal 16x16 padding area.
	padRect := image.Rect(logicalW, logicalH, iw, ih)
	want := make([]byte, 4*padRect.Dx()*padRect.Dy())
	for i := range want {
		want[i] = byte((i*37 + 13) & 0xff)
	}
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{
		{Pixels: want, Region: padRect},
	}); err != nil {
		t.Fatalf("WritePixels padding region %v: %v", padRect, err)
	}

	got := make([]byte, len(want))
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: got, Region: padRect},
	}); err != nil {
		t.Fatalf("ReadPixels padding region %v: %v", padRect, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadPixels padding region mismatch")
	}

	// Region exceeding internal bounds must still be rejected.
	oobRect := image.Rect(0, 0, iw+1, ih)
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{
		{Pixels: make([]byte, 4*oobRect.Dx()*oobRect.Dy()), Region: oobRect},
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WritePixels out of internal bounds = %v, want ErrInvalidArgument", err)
	}
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: make([]byte, 4*oobRect.Dx()*oobRect.Dy()), Region: oobRect},
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ReadPixels out of internal bounds = %v, want ErrInvalidArgument", err)
	}

	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
}

// TestSurfaceMethodsConcurrentClose verifies under -race that non-render-thread
// calls (Surface.SetWindowState, Surface.Kept, SetMainThreadRunner) running
// concurrently with Graphics.Close do not race on g.dev or use-after-free.
func TestSurfaceMethodsConcurrentClose(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	s := &Surface{
		g:    g,
		id:   999,
		caps: SurfaceCaps{Flags: SurfaceCapFlagKept},
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			for i := range 200 {
				s.SetWindowState(i%2 == 0, id%2 == 0, false)
				_ = s.Kept()
				if i%8 == 0 {
					s.ResetKept()
				}
				if i%16 == 0 {
					g.SetMainThreadRunner(nil)
				}
			}
		}(worker)
	}

	close(start)
	runtime.Gosched()
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
}

// TestSharedUploadArenaActiveAndRollover verifies that backends advertising
// CapFlagSharedUploadArena activate the GPU-mapped shared upload arena without
// pre-allocating Go heap payload buffers, automatically rotate arenas when
// continuous WritePixels/DrawTriangles exceed capacity, preserve pixel data
// integrity across rollovers, and release all native resources cleanly on Close.
func TestSharedUploadArenaActiveAndRollover(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	closed := false
	defer func() {
		if !closed {
			_ = g.Close()
		}
	}()

	if g.Caps().Flags&CapFlagSharedUploadArena == 0 {
		if g.Caps().Backend == BackendNull {
			t.Fatalf("null backend must advertise CapFlagSharedUploadArena")
		}
		t.Skip("backend does not advertise CapFlagSharedUploadArena")
	}
	if !g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = false, want true")
	}

	// Verify lazy Go heap payload init: no slot should have allocated payRaw yet.
	for i := range g.ring.n {
		if len(g.ring.slots[i].payRaw) != 0 || len(g.ring.slots[i].payload) != 0 {
			t.Fatalf("slot[%d] pre-allocated Go heap payload: raw=%d pay=%d",
				i, len(g.ring.slots[i].payRaw), len(g.ring.slots[i].payload))
		}
	}

	initialCap := len(g.shared.buf)
	if initialCap <= 0 {
		t.Fatalf("shared arena capacity = %d, want > 0", initialCap)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}

	const imgW, imgH = 256, 256
	img, err := g.NewImage(imgW, imgH, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage: %v", err)
	}

	// Stream 64 KiB stripes continuously across more than 2x arena capacity without
	// calling End() in between so WritePixels triggers automatic arena rollovers.
	const stripeH = 64
	const stripeBytes = imgW * stripeH * 4
	const fullBytes = imgW * imgH * 4
	passes := (initialCap*2)/fullBytes + 2

	want := make([]byte, fullBytes)
	prevArenaID := g.shared.arenaID
	rotations := 0

	for pass := range passes {
		for s := 0; s < imgH/stripeH; s++ {
			off := s * stripeBytes
			stripe := want[off : off+stripeBytes]
			seed := byte((pass*31 + s*17 + 5) & 0xff)
			for i := range stripe {
				stripe[i] = byte((int(seed) + i*13) & 0xff)
			}
			rect := image.Rect(0, s*stripeH, imgW, (s+1)*stripeH)
			if err := img.WritePixels([]graphicsdriver.PixelsArgs{
				{Pixels: stripe, Region: rect},
			}); err != nil {
				t.Fatalf("WritePixels pass=%d stripe=%d: %v", pass, s, err)
			}
			if g.shared.arenaID != prevArenaID {
				rotations++
				prevArenaID = g.shared.arenaID
			}
		}
	}
	if rotations == 0 {
		t.Fatalf("expected at least one shared arena rollover after writing %d bytes into %d-byte arena",
			passes*fullBytes, initialCap)
	}

	got := make([]byte, fullBytes)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: got, Region: image.Rect(0, 0, imgW, imgH)},
	}); err != nil {
		t.Fatalf("ReadPixels after rollover: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pixel readback mismatch after shared arena rollover")
	}

	// Single WritePixels exceeding initialCap forces dynamic arena growth via acquireUploadArena(minBytes).
	if initialCap <= 1<<20 {
		const bigW, bigH = 512, 256 // 512 KiB (> null backend 256 KiB default)
		bigImg, err := g.NewImage(bigW, bigH, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatalf("NewImage big: %v", err)
		}
		bigWant := make([]byte, bigW*bigH*4)
		for i := range bigWant {
			bigWant[i] = byte((i*41 + 7) & 0xff)
		}
		if err := bigImg.WritePixels([]graphicsdriver.PixelsArgs{
			{Pixels: bigWant, Region: image.Rect(0, 0, bigW, bigH)},
		}); err != nil {
			t.Fatalf("WritePixels big (%d bytes): %v", len(bigWant), err)
		}
		bigGot := make([]byte, len(bigWant))
		if err := bigImg.ReadPixels([]graphicsdriver.PixelsArgs{
			{Pixels: bigGot, Region: image.Rect(0, 0, bigW, bigH)},
		}); err != nil {
			t.Fatalf("ReadPixels big: %v", err)
		}
		if !bytes.Equal(bigGot, bigWant) {
			t.Fatalf("big image readback mismatch after arena growth")
		}
		bigImg.Dispose()
	}

	// Also exercise DrawTriangles rollover when remaining shared arena space is exhausted.
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End before draw rollover: %v", err)
	}
	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader: %v", err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	// Position cursor at the end of the current shared arena so DrawTriangles must rotate it.
	g.shared.batchStart = len(g.shared.buf)
	g.shared.cursor = len(g.shared.buf)
	arenaBeforeDraw := g.shared.arenaID

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, imgW, imgH, 0, 0, imgW, imgH, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, imgW, imgH), IndexCount: len(is)}}
	if err := g.DrawTriangles(img, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatalf("DrawTriangles rollover: %v", err)
	}
	if g.shared.arenaID == arenaBeforeDraw && g.shared.cursor == len(g.shared.buf) {
		t.Fatalf("expected DrawTriangles to rotate exhausted shared arena")
	}

	sh.Dispose()
	img.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End final: %v", err)
	}

	// Go heap payload buffers must remain unallocated throughout the shared arena fast path.
	for i := range g.ring.n {
		if len(g.ring.slots[i].payRaw) != 0 || len(g.ring.slots[i].payload) != 0 {
			t.Fatalf("slot[%d] allocated Go heap payload on shared arena fast path: raw=%d pay=%d",
				i, len(g.ring.slots[i].payRaw), len(g.ring.slots[i].payload))
		}
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatalf("DebugStats: %v", err)
	}
	if st.LiveImages != 0 || st.LiveShaders != 0 || st.LiveSurfaces != 0 {
		t.Fatalf("unexpected live handles before Close: %+v", st)
	}

	closed = true
	if err := g.Close(); err != nil {
		t.Fatalf("Close (leak check): %v", err)
	}
	if g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = true after Close, want false")
	}
}

// TestSharedUploadArenaShrinksAfterLargeUpload verifies that an arena grown for one upload
// larger than the default arena serves only the batch that needed it: the next submit, whether
// it ends a frame or not, rotates back to a default-size arena, so the native driver can release
// the large buffer once the GPU is done with it. Before, the grown arena stayed active until its
// slack filled, which an app that stops drawing never does.
func TestSharedUploadArenaShrinksAfterLargeUpload(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer g.Close()
	if g.Caps().Flags&CapFlagSharedUploadArena == 0 {
		t.Skip("backend does not advertise CapFlagSharedUploadArena")
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	defaultCap := len(g.shared.buf)
	if defaultCap == 0 || g.sharedDefaultCap != defaultCap {
		t.Fatalf("default arena capacity = %d, recorded %d", defaultCap, g.sharedDefaultCap)
	}

	// One write a quarter larger than the default arena, then one that is smaller, each
	// followed by a different kind of submit.
	w := 1024
	h := (defaultCap + defaultCap/4) / (w * 4)
	img, err := g.NewImage(w, h, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage: %v", err)
	}
	defer img.Dispose()
	want := make([]byte, w*h*4)
	for _, mode := range []graphicsdriver.FlushMode{graphicsdriver.FlushModeIntermediate, graphicsdriver.FlushModeEndFrame} {
		for i := range want {
			want[i] = byte(i*7 + int(mode))
		}
		if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: want, Region: image.Rect(0, 0, w, h)}}); err != nil {
			t.Fatalf("WritePixels: %v", err)
		}
		grown := len(g.shared.buf)
		if grown < len(want) {
			t.Fatalf("arena capacity %d after a %d-byte write, want the write in the arena", grown, len(want))
		}
		if g.Caps().Backend == BackendMetal && grown >= 2*len(want) {
			// The Metal driver sizes large buffers to a 1 MiB granule, not a power of two.
			t.Errorf("Metal arena for a %d-byte write has %d bytes, want less than twice the write", len(want), grown)
		}
		if err := g.End(mode); err != nil {
			t.Fatalf("End(%v): %v", mode, err)
		}
		// The Metal driver hands out exactly the default size for a default request; other
		// backends may hand back a larger idle arena from their pool, which then counts as
		// their default.
		if got := len(g.shared.buf); g.Caps().Backend == BackendMetal && got != defaultCap {
			t.Fatalf("arena capacity after End(%v) = %d, want the default %d", mode, got, defaultCap)
		} else if got != g.sharedDefaultCap {
			t.Fatalf("arena capacity after End(%v) = %d, want a default-size arena (%d)", mode, got, g.sharedDefaultCap)
		}
		got := make([]byte, len(want))
		if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, w, h)}}); err != nil {
			t.Fatalf("ReadPixels: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("readback mismatch after End(%v)", mode)
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
}

// TestAcquireSharedArenaFailurePreservesShared verifies BC-4.4:
//  1. Requesting an arena larger than caps.MaxUploadArenaBytes (256 MiB) or
//     suffering a transient rotation failure returns false WITHOUT clearing the
//     existing valid shared upload arena mapping.
//  2. A single-batch heap fallback (forceHeap) leaves g.shared intact so the
//     next batch immediately resumes shared zero-copy uploads.
//  3. When g.shared starts unacquired (or was cleared by Trim) and the device
//     advertises CapFlagSharedUploadArena, the next !FlushIntermediate frame
//     boundary automatically re-acquires the shared upload arena.
func TestAcquireSharedArenaFailurePreservesShared(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	if g.Caps().Flags&CapFlagSharedUploadArena == 0 {
		t.Skip("backend does not advertise CapFlagSharedUploadArena")
	}
	if !g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = false initially, want true")
	}
	if g.maxUploadArenaBytes() == 0 {
		t.Fatalf("maxUploadArenaBytes() = 0, want > 0")
	}

	origArenaID := g.shared.arenaID
	origBufLen := len(g.shared.buf)

	// Request larger than caps.MaxUploadArenaBytes (e.g. 512 MiB > 256 MiB) must
	// return false WITHOUT destroying the existing valid shared mapping.
	oversize := g.maxUploadArenaBytes() + (1 << 20)
	if g.acquireSharedArena(oversize) {
		t.Fatalf("acquireSharedArena(%d) succeeded unexpectedly", oversize)
	}
	if !g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = false after >MaxUploadArenaBytes request, want true (non-destructive fallback)")
	}
	if g.shared.arenaID != origArenaID || len(g.shared.buf) != origBufLen {
		t.Fatalf("existing shared arena mutated on oversize request: got (id=%d, len=%d), want (id=%d, len=%d)",
			g.shared.arenaID, len(g.shared.buf), origArenaID, origBufLen)
	}

	// Single-batch forceHeap fallback leaves g.shared intact for subsequent batches.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 16*16*4)
	for i := range want {
		want[i] = byte((i*29 + 3) & 0xff)
	}
	g.ring.cur().forceHeap = true
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{
		{Pixels: want, Region: image.Rect(0, 0, 16, 16)},
	}); err != nil {
		t.Fatalf("WritePixels with forceHeap fallback: %v", err)
	}
	if g.ring.cur().usingShared {
		t.Fatalf("expected heap fallback batch to have usingShared == false")
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End heap fallback batch: %v", err)
	}

	// Next batch automatically resumes using the surviving shared arena.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{
		{Pixels: want, Region: image.Rect(0, 0, 16, 16)},
	}); err != nil {
		t.Fatalf("WritePixels after fallback: %v", err)
	}
	if !g.ring.cur().usingShared {
		t.Fatalf("expected batch after fallback to resume usingShared == true")
	}
	got := make([]byte, len(want))
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{
		{Pixels: got, Region: image.Rect(0, 0, 16, 16)},
	}); err != nil {
		t.Fatalf("ReadPixels after shared resume: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pixel mismatch after shared resume")
	}

	// Simulate initial unacquired state (g.shared.clear()): FlushIntermediate does
	// not re-acquire, while !FlushIntermediate (FlushModeEndFrame) re-acquires.
	g.shared.clear()
	if g.SharedUploadArenaActive() {
		t.Fatalf("expected SharedUploadArenaActive() == false after clear")
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End(Intermediate): %v", err)
	}
	if g.SharedUploadArenaActive() {
		t.Fatalf("FlushModeIntermediate unexpectedly re-acquired shared arena")
	}
	img.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(EndFrame): %v", err)
	}
	if !g.SharedUploadArenaActive() {
		t.Fatalf("expected !FlushIntermediate frame boundary to re-acquire shared upload arena")
	}
}

// TestDrawTrianglesRejectsSrcEqualsDst verifies that using the same image as
// both destination and source is rejected with ErrInvalidArgument and leaves
// the device usable afterwards.
func TestDrawTrianglesRejectsSrcEqualsDst(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = img
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 16, 16), IndexCount: len(is)}}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(img, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End with src == dst = %v, want ErrInvalidArgument", err)
	}

	// Device must remain healthy for cleanup and subsequent frames.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	sh.Dispose()
	img.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End cleanup after rejected batch: %v", err)
	}
}

// TestSetVerticesEmptyAndScissorEdgeCases verifies that empty vertex/index slices
// are a clean no-op and that zero-index or completely out-of-bounds scissor
// regions are skipped cleanly without drawing or failing.
func TestSetVerticesEmptyAndScissorEdgeCases(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}

	// Empty vertex or index slice must be a clean no-op.
	if err := g.SetVertices(nil, nil); err != nil {
		t.Fatalf("SetVertices(nil, nil): %v", err)
	}
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 16, 16, 0, 0, 16, 16, 1, 1, 1, 1)
	if err := g.SetVertices(vs, nil); err != nil {
		t.Fatalf("SetVertices(vs, nil): %v", err)
	}
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatalf("SetVertices(vs, is): %v", err)
	}

	uniforms := make([]uint32, InternalUniformDwords+uint32(prog.UniformDwordCount))
	uniforms[56] = 0x3f800000
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	// Mix of zero-index, completely out-of-bounds, and partially out-of-bounds scissor rects.
	regions := []graphicsdriver.DstRegion{
		{Region: image.Rect(0, 0, 16, 16), IndexCount: 0},
		{Region: image.Rect(-20, -20, -5, -5), IndexCount: 0},
		{Region: image.Rect(100, 100, 120, 120), IndexCount: 0},
		{Region: image.Rect(-4, -4, 8, 8), IndexCount: len(is)},
	}
	if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles scissor edge cases: %v", err)
	}
	sh.Dispose()
	src.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End: %v", err)
	}
}

// TestABIVersionMismatchHandshake verifies both directions of the ABI version handshake:
//  1. Native ggfx_device_create rejects a caller with a different ABI version before
//     writing to out_dev or out_caps.
//  2. The Go loader rejects a library reporting a different ABI version, closes it, and
//     does not cache it (covering explicit path loading as well as candidate scanning).
func TestABIVersionMismatchHandshake(t *testing.T) {
	// Direction 1: native library refuses mismatched caller without touching output structs.
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	for _, fakeVer := range []uint32{DriverABIVersion - 1, DriverABIVersion + 1} {
		opts := DeviceOptions{
			StructSize: uint32(unsafe.Sizeof(DeviceOptions{})),
			ABIVersion: fakeVer,
			Backend:    BackendAuto,
		}
		const sentinelDev = uintptr(0xDEADBEEF)
		outDev := sentinelDev
		var outCaps DriverCaps
		capsBytes := unsafe.Slice((*byte)(unsafe.Pointer(&outCaps)), unsafe.Sizeof(outCaps))
		for i := range capsBytes {
			capsBytes[i] = 0xA5
		}
		var errBuf [256]byte
		st := g.lib.deviceCreate(&opts, &outDev, &outCaps, &errBuf[0], uintptr(len(errBuf)))
		err := statusToError("device_create", st, errBuf[:])
		if !errors.Is(err, ErrABIMismatch) {
			t.Fatalf("deviceCreate(ver=%d) = %v, want ErrABIMismatch", fakeVer, err)
		}
		if outDev != sentinelDev {
			t.Fatalf("deviceCreate(ver=%d) mutated outDev to %#x", fakeVer, outDev)
		}
		for i, b := range capsBytes {
			if b != 0xA5 {
				t.Fatalf("deviceCreate(ver=%d) mutated outCaps[%d] = %#x, want 0xA5", fakeVer, i, b)
			}
		}
	}

	// Direction 2: Go loader checks ggfx_abi_version FIRST before looking up any
	// other symbol (BC-4.1 / Astra M15), so an older ABI v2 library lacking v3
	// symbols like ggfx_device_trim returns ErrABIMismatch (not ErrBackendUnavailable),
	// closes the handle immediately, and is not cached.
	origOpen := openLibraryHandleFn
	origLookup := lookupLibrarySymbolFn
	origClose := closeLibraryFn
	origCallABI := callABIVersionFn
	defer func() {
		openLibraryHandleFn = origOpen
		lookupLibrarySymbolFn = origLookup
		closeLibraryFn = origClose
		callABIVersionFn = origCallABI
	}()

	for _, fakeVer := range []uint32{DriverABIVersion - 1, DriverABIVersion + 1} {
		const fakeHandle = uintptr(0xCAFE)
		const fakeABIFn = uintptr(0xBEEF)
		closedHandle := uintptr(0)
		var lookedUp []string

		openLibraryHandleFn = func(path string) (string, uintptr, error) {
			return path, fakeHandle, nil
		}
		lookupLibrarySymbolFn = func(h uintptr, name string) (uintptr, error) {
			lookedUp = append(lookedUp, name)
			if name == "ggfx_abi_version" {
				return fakeABIFn, nil
			}
			// Simulate an older/incompatible library missing v3 exports like ggfx_device_trim.
			return 0, errors.New("symbol not found: " + name)
		}
		callABIVersionFn = func(fn uintptr) uint32 {
			if fn != fakeABIFn {
				t.Errorf("callABIVersionFn called with %#x, want %#x", fn, fakeABIFn)
			}
			return fakeVer
		}
		closeLibraryFn = func(h uintptr) {
			closedHandle = h
		}

		fakePath := "/nonexistent/fake-abi-mismatch.so"
		if _, err := loadExplicitLibrary(fakePath, nil); !errors.Is(err, ErrABIMismatch) {
			t.Fatalf("loadExplicitLibrary(ver=%d) = %v, want ErrABIMismatch", fakeVer, err)
		}
		if len(lookedUp) != 1 || lookedUp[0] != "ggfx_abi_version" {
			t.Fatalf("loadExplicitLibrary(ver=%d) looked up %v, want only [ggfx_abi_version] before rejecting", fakeVer, lookedUp)
		}
		if closedHandle != fakeHandle {
			t.Fatalf("loadExplicitLibrary(ver=%d) did not close mismatched handle: got %#x, want %#x", fakeVer, closedHandle, fakeHandle)
		}
		libCacheMu.Lock()
		_, cached := libCache[fakePath]
		libCacheMu.Unlock()
		if cached {
			t.Fatalf("loadExplicitLibrary(ver=%d) cached mismatched library", fakeVer)
		}
	}

	// Direction 3: When ggfx_abi_version matches DriverABIVersion (3) but a v3
	// symbol (e.g. ggfx_device_trim) is missing, loader closes handle and reports
	// ErrBackendUnavailable.
	{
		const fakeHandle = uintptr(0xD00D)
		closedHandle := uintptr(0)
		openLibraryHandleFn = func(path string) (string, uintptr, error) {
			return path, fakeHandle, nil
		}
		lookupLibrarySymbolFn = func(h uintptr, name string) (uintptr, error) {
			if name == "ggfx_device_trim" {
				return 0, errors.New("missing ggfx_device_trim")
			}
			return uintptr(0x1000), nil
		}
		callABIVersionFn = func(fn uintptr) uint32 {
			return DriverABIVersion
		}
		closeLibraryFn = func(h uintptr) {
			closedHandle = h
		}
		fakePath := "/nonexistent/fake-missing-trim.so"
		if _, err := loadExplicitLibrary(fakePath, nil); !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("loadExplicitLibrary(missing trim) = %v, want ErrBackendUnavailable", err)
		}
		if closedHandle != fakeHandle {
			t.Fatalf("loadExplicitLibrary(missing trim) did not close handle: got %#x, want %#x", closedHandle, fakeHandle)
		}
	}
}

// TestDeviceLostReporting verifies that ErrDeviceLost is surfaced cleanly by the
// Go adapter's status conversion and error handling.
func TestDeviceLostReporting(t *testing.T) {
	if err := statusToError("submit", StatusErrDeviceLost, []byte("device is lost\x00")); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("statusToError(StatusErrDeviceLost) = %v, want ErrDeviceLost", err)
	}
	if err := statusToError("read_pixels", StatusErrDeviceLost, nil); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("statusToError(read_pixels, StatusErrDeviceLost) = %v, want ErrDeviceLost", err)
	}
	if err := statusToError("acquire_upload_arena", StatusErrDeviceLost, []byte("lost\x00")); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("statusToError(acquire_upload_arena, StatusErrDeviceLost) = %v, want ErrDeviceLost", err)
	}
}

// TestOffscreenBatchAbortRecovery verifies that aborting a batch after recording
// offscreen WritePixels and DrawTriangles commands (via an invalid later draw in
// the same batch) discards the uncommitted GPU work, rolls back tracked image
// layouts cleanly, preserves pre-batch pixel contents deterministically, and
// leaves the device usable for subsequent uploads, draws, and readbacks with
// zero Vulkan validation errors.
func TestOffscreenBatchAbortRecovery(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	// Frame 1: initialize src (green) and dst (red) and submit cleanly.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, 8*8)
	green := bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, 8*8)
	blue := bytes.Repeat([]byte{0x00, 0x00, 0xff, 0xff}, 8*8)
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: green, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: red, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End frame 1: %v", err)
	}

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcsValid, srcsSelf [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcsValid[0] = src
	srcsSelf[0] = dst
	fullRect := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}

	// Frame 2: record offscreen upload + offscreen render pass, then fail replay with src == dst.
	// The uncommitted command buffer must be discarded and tracked layouts rolled back without
	// putting the device into a terminal lost state.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: blue, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsValid, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsSelf, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End aborted offscreen batch = %v, want ErrInvalidArgument", err)
	}

	// Frame 3: device must remain healthy, and dst must deterministically retain its pre-batch
	// contents (red) because the uncommitted command buffer from frame 2 never executed.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8*8*4)
	if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("ReadPixels after offscreen abort: %v", err)
	}
	if !bytes.Equal(got, red) {
		t.Fatalf("dst contents after aborted batch = %v..., want pre-batch red %v...", got[:4], red[:4])
	}

	// Continue drawing and uploading to the exact same images to verify rolled-back layouts
	// produce valid transitions and expected pixels.
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsValid, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 4, 8), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatalf("DrawTriangles after recovery: %v", err)
	}
	if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: blue[:4*8*4], Region: image.Rect(4, 0, 8, 8)}}); err != nil {
		t.Fatalf("WritePixels after recovery: %v", err)
	}
	if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("ReadPixels after recovery draw/upload: %v", err)
	}
	sh.Dispose()
	src.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End frame 3: %v", err)
	}

	px := func(x, y int) [4]byte {
		o := (y*8 + x) * 4
		return [4]byte{got[o], got[o+1], got[o+2], got[o+3]}
	}
	if p := px(0, 0); p != ([4]byte{0, 255, 0, 255}) {
		t.Fatalf("px(0,0) after recovery = %v, want green", p)
	}
	if p := px(7, 7); p != ([4]byte{0, 0, 255, 255}) {
		t.Fatalf("px(7,7) after recovery = %v, want blue", p)
	}
}

// TestAbortedBatchInvalidatesVertices verifies ABI v3 two-phase batch semantics
// for vertex state:
//  1. Geometry bound inside a rejected batch never becomes active vertex/index
//     state: when no prior vertices were committed, drawing without SetVertices
//     after a rejected batch fails with ErrInvalidArgument.
//  2. When a prior intermediate batch committed valid vertices and a later batch
//     fails Pass 1 preflight validation (e.g. src == dst), Pass 1 performs zero
//     backend mutations so the rejected batch's degenerate quad is never bound
//     and the previously committed valid quad remains intact.
func TestAbortedBatchInvalidatesVertices(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, 8*8)
	green := bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, 8*8)
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: green, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: red, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End setup frame: %v", err)
	}

	validQuad := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(validQuad, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	degenerateQuad := make([]float32, 4*graphics.VertexFloatCount) // all zeros
	is := graphics.QuadIndices()
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcsValid, srcsSelf [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcsValid[0] = src
	srcsSelf[0] = dst
	fullRect := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}

	// Phase 1: with no active vertices at start of frame, a rejected batch that
	// binds degenerateQuad must NOT leave vertices_valid == true.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(degenerateQuad, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsSelf, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End rejected batch 1 = %v, want ErrInvalidArgument", err)
	}

	// Drawing without SetVertices must fail with ErrInvalidArgument because the
	// rejected batch's degenerateQuad did not commit. The adapter rejects the draw
	// itself, so the batch it would have been in still succeeds.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsValid, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("DrawTriangles without SetVertices after rejected batch = %v, want ErrInvalidArgument", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End after a rejected draw: %v", err)
	}

	// Phase 2: commit validQuad in an intermediate batch, then submit a rejected
	// batch binding degenerateQuad + src == dst. ABI v3 Pass 1 rejects with zero
	// mutations, so validQuad stays bound natively, but the adapter cannot tell
	// which binding survived: a draw must set its vertices again, after which it
	// draws green.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(validQuad, is); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End valid intermediate batch: %v", err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(degenerateQuad, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsSelf, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End rejected intermediate batch = %v, want ErrInvalidArgument", err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsValid, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("DrawTriangles without SetVertices after rejected intermediate batch = %v, want ErrInvalidArgument", err)
	}
	if err := g.SetVertices(validQuad, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsValid, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8*8*4)
	if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("ReadPixels after zero-mutation rejection: %v", err)
	}
	sh.Dispose()
	src.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End cleanup frame: %v", err)
	}
	if g.Caps().Backend != BackendNull && !bytes.Equal(got, green) {
		t.Fatalf("dst pixels after a rejected batch and SetVertices again = %v..., want green %v...", got[:4], green[:4])
	}
}

// TestAbortedBatchRequeuesDisposals verifies that disposals encoded before and after
// a failing command in a recoverable batch are re-queued idempotently at the front of
// the next batch without stranding native handles or recycling IDs prematurely.
func TestAbortedBatchRequeuesDisposals(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img1, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	img2, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveImages != 2 || st.LiveShaders != 1 {
		t.Fatalf("initial DebugStats = %+v, want LiveImages=2 LiveShaders=1", st)
	}

	// Failing batch with img1.Dispose() BEFORE the failing draw and img2/sh.Dispose() AFTER.
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcsSelf [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcsSelf[0] = img2
	fullRect := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img1.Dispose()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(img2, srcsSelf, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	img2.Dispose()
	sh.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End failing batch with disposals = %v, want ErrInvalidArgument", err)
	}

	// Retry batch carries the re-queued disposals at its front and drops native counts to 0.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End retry batch: %v", err)
	}

	st, err = g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveImages != 0 || st.LiveShaders != 0 {
		t.Fatalf("DebugStats after retry = %+v, want LiveImages=0 LiveShaders=0", st)
	}
}

// TestConsecutiveRenderPassesSameDestination exercises consecutive render passes
// targeting the same destination image across an intervening upload and across
// non-presenting EndFrame boundaries, verifying pixel output and Vulkan sync validation.
func TestConsecutiveRenderPassesSameDestination(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	srcA, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, 8*8)
	blue := bytes.Repeat([]byte{0x00, 0x00, 0xff, 0xff}, 8*8)
	if err := srcA.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: red, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcsA, srcsB [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcsA[0] = srcA
	srcsB[0] = srcB

	// Render pass 1: draw red into left half of dst.
	if err := g.DrawTriangles(dst, srcsA, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 4, 8), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	// Close render pass 1 with an intervening upload to srcB, then open render pass 2 on dst
	// (unchanged COLOR_ATTACHMENT_OPTIMAL layout, loadOp=LOAD) drawing blue into right half.
	if err := srcB.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: blue, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsB, sh, []graphicsdriver.DstRegion{{Region: image.Rect(4, 0, 8, 8), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	// Frame 2 (across rotated frame slot): draw blue over top-left quarter while preserving bottom-left.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(dst, srcsB, sh, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 4, 4), IndexCount: len(is)}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8*8*4)
	if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	sh.Dispose()
	srcA.Dispose()
	srcB.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	// Verify (0,0) is blue, (0,7) stayed red, (7,7) stayed blue.
	px := func(x, y int) [4]byte {
		o := (y*8 + x) * 4
		return [4]byte{got[o], got[o+1], got[o+2], got[o+3]}
	}
	if p := px(0, 0); p != ([4]byte{0, 0, 255, 255}) {
		t.Fatalf("px(0,0) = %v, want blue", p)
	}
	if p := px(0, 7); p != ([4]byte{255, 0, 0, 255}) {
		t.Fatalf("px(0,7) = %v, want red", p)
	}
	if p := px(7, 7); p != ([4]byte{0, 0, 255, 255}) {
		t.Fatalf("px(7,7) = %v, want blue", p)
	}
}

// TestFailedBatchInvalidatesUncommittedImages verifies BC-4.2: when a batch
// fails with a recoverable error, the Zig ABI v3 replayer rolls back all
// OP_NEW_IMAGE handles in that batch and Go zigdriver immediately invalidates
// those uncommitted *Image instances (recycling their IDs, rejecting subsequent
// WritePixels/ReadPixels/DrawTriangles/ClearDepth locally with ErrUnknownHandle,
// and making Dispose a no-op that never emits OP_DISPOSE_IMAGE).
func TestFailedBatchInvalidatesUncommittedImages(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	// Frame 1: commit one baseline image and shader.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	committed, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End frame 1: %v", err)
	}

	// Frame 2: create two uncommitted images (one left live, one also disposed in
	// the same batch), then force a recoverable batch rejection via src == dst.
	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcsSelf [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcsSelf[0] = committed
	fullRect := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	uncommitted, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	uncommittedID := uncommitted.(*Image).id

	createdThenDisposed, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	createdThenDisposed.Dispose()

	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if err := g.DrawTriangles(committed, srcsSelf, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("End failing batch = %v, want ErrInvalidArgument", err)
	}

	// Native side must still have only the 1 committed image (uncommitted ones rolled back).
	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveImages != 1 {
		t.Fatalf("LiveImages after failed batch = %d, want 1", st.LiveImages)
	}

	// Uncommitted image must reject all operations locally without encoding commands.
	cmdCountBefore := g.ring.cur().cmdCount
	buf := make([]byte, 8*8*4)
	if err := uncommitted.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 8, 8)}}); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("WritePixels on failed-create image = %v, want ErrUnknownHandle", err)
	}
	if err := uncommitted.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 8, 8)}}); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("ReadPixels on failed-create image = %v, want ErrUnknownHandle", err)
	}
	if err := uncommitted.ClearDepth(1.0, image.Rect(0, 0, 8, 8)); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("ClearDepth on failed-create image = %v, want ErrUnknownHandle", err)
	}
	var noSrcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	if err := g.DrawTriangles(uncommitted, noSrcs, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("DrawTriangles(dst=failed-create) = %v, want ErrUnknownHandle", err)
	}
	var failedSrc [graphics.ShaderSrcImageCount]graphicsdriver.Image
	failedSrc[0] = uncommitted
	if err := g.DrawTriangles(committed, failedSrc, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("DrawTriangles(src=failed-create) = %v, want ErrUnknownHandle", err)
	}
	uncommitted.Dispose()
	if g.ring.cur().cmdCount != cmdCountBefore {
		t.Fatalf("operations on invalidated image unexpectedly encoded commands: got %d, want %d", g.ring.cur().cmdCount, cmdCountBefore)
	}

	// Frame 3: creating a new image must recycle uncommittedID cleanly without ErrDuplicateHandle.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	fresh, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	if gotID := fresh.(*Image).id; gotID != uncommittedID {
		t.Fatalf("fresh image ID = %d, want recycled uncommittedID=%d", gotID, uncommittedID)
	}
	for i := range buf {
		buf[i] = byte(i + 1)
	}
	if err := fresh.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: buf, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("WritePixels on fresh image: %v", err)
	}
	got := make([]byte, len(buf))
	if err := fresh.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("ReadPixels on fresh image: %v", err)
	}
	if !bytes.Equal(got, buf) {
		t.Fatalf("pixel mismatch on fresh image after recovery")
	}
	fresh.Dispose()
	committed.Dispose()
	sh.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End cleanup frame: %v", err)
	}

	st, err = g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveImages != 0 || st.LiveShaders != 0 {
		t.Fatalf("unexpected live handles after cleanup: %+v", st)
	}
}

// TestSharedSetVerticesZeroPinnerEndToEnd verifies BC-4.4: SetVertices writes
// directly into the GPU-mapped shared upload arena with 0 runtime.Pinner calls,
// rotates at an empty-payload batch boundary when the shared arena is exhausted,
// and falls back to HOST_PTR + Pinner without corrupting g.shared when the
// current batch already has shared writes and the remaining tail is too small.
func TestSharedSetVerticesZeroPinnerEndToEnd(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	if g.Caps().Flags&CapFlagSharedUploadArena == 0 {
		t.Skip("backend does not advertise CapFlagSharedUploadArena")
	}

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	green := bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, 8*8)
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: green, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	fullRect := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}

	// Path 1: normal shared SetVertices uses VerticesFlagSharedArena with 0 Pinner calls.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	cur := g.ring.cur()
	if cur.pinCount != 0 {
		t.Fatalf("shared SetVertices pinCount = %d, want 0", cur.pinCount)
	}
	cmd0 := (*CmdSetVertices)(unsafe.Pointer(&cur.cmdBytes()[0]))
	if cmd0.Hdr.Flags&VerticesFlagSharedArena == 0 {
		t.Fatalf("expected VerticesFlagSharedArena on shared SetVertices")
	}
	if err := g.DrawTriangles(dst, srcs, sh, fullRect, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	if g.Caps().Backend != BackendNull {
		got := make([]byte, len(green))
		if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, green) {
			t.Fatalf("shared SetVertices draw output mismatch: got %v, want green", got[:4])
		}
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}

	// Path 2: current batch already has shared writes and tail cannot hold vertices ->
	// SetVertices falls back to HOST_PTR + Pinner without rotating or clearing g.shared.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	// Start the batch at the arena's last aligned offset, so a 1x1 upload lands
	// there on every backend: a single row carries no row padding, even where
	// RowPitchAlign is 256 (DX12), and the offset honors the arena's placement
	// alignment, which is 512 on DX12. A 4x4 upload there would need
	// 3*256+16 bytes on DX12 and rotate the arena instead, after which
	// SetVertices would fit the new arena with no Pinner calls.
	align := g.shared.alignment()
	g.shared.batchStart = (len(g.shared.buf) - align) &^ (align - 1)
	g.shared.cursor = g.shared.batchStart
	arenaBefore := g.shared.arenaID
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: green[:4], Region: image.Rect(0, 0, 1, 1)}}); err != nil {
		t.Fatal(err)
	}
	cur = g.ring.cur()
	if !cur.usingShared {
		t.Fatalf("expected cur.usingShared == true after WritePixels")
	}
	if g.shared.arenaID != arenaBefore {
		t.Fatalf("1x1 WritePixels rotated the shared arena")
	}
	// Mark the rest of the arena used by this batch. Where the arena alignment
	// is coarser than the vertex alignment (DX12), the bytes after the upload
	// could otherwise still hold the quad.
	g.shared.cursor = len(g.shared.buf)
	cur.payLen = g.shared.cursor - g.shared.batchStart
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	if g.ring.cur().pinCount != 2 {
		t.Fatalf("HOST_PTR fallback SetVertices pinCount = %d, want 2", g.ring.cur().pinCount)
	}
	if g.shared.arenaID != arenaBefore || !g.SharedUploadArenaActive() {
		t.Fatalf("HOST_PTR fallback unexpectedly mutated or disabled g.shared")
	}
	sh.Dispose()
	src.Dispose()
	dst.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
}

// TestTrimAndReacquire verifies BC-3 / §3: Trim flushes pending commands before
// invoking ggfx_device_trim, safely clears Go's shared upload arena mapping,
// preserves live image contents, and allows automatic re-acquisition on the next
// frame boundary.
func TestTrimAndReacquire(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 8*8*4)
	for i := range want {
		want[i] = byte((i*19 + 7) & 0xff)
	}
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: want, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	// Leave commands unsubmitted when calling Trim() so Trim must flush intermediate first.
	if g.ring.cur().cmdCount == 0 {
		t.Fatalf("expected pending commands before Trim")
	}
	if err := g.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if g.ring.cur().cmdCount != 0 {
		t.Fatalf("Trim left %d unsubmitted commands", g.ring.cur().cmdCount)
	}
	if g.SharedUploadArenaActive() {
		t.Fatalf("expected SharedUploadArenaActive() == false immediately after Trim")
	}

	// Live image pixels must remain intact across Trim.
	got := make([]byte, len(want))
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("ReadPixels after Trim: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pixel mismatch after Trim")
	}

	// Next frame completes cleanly and re-acquires shared upload arena if supported.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End after Trim: %v", err)
	}
	if g.Caps().Flags&CapFlagSharedUploadArena != 0 && !g.SharedUploadArenaActive() {
		t.Fatalf("expected shared upload arena to re-acquire at frame boundary after Trim")
	}
}

// Test3DDepthAndRenderState verifies first-class ABI v3 3D capabilities:
// Capabilities().Supports3D, NewDepthImage, ClearDepth (valid, clamped, empty,
// non-depth no-op, invalid depth), 3D shaders (Is3D + VertexReadsUserUniforms),
// and DrawTriangles with non-zero RenderState.
func Test3DDepthAndRenderState(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	caps := g.Capabilities()
	want3D := g.Caps().Flags&CapFlagSupports3D != 0
	if caps.Supports3D != want3D {
		t.Fatalf("Capabilities().Supports3D = %v, want %v", caps.Supports3D, want3D)
	}

	prog3D, err := shader.CompileUser3D([]byte(`
struct Uniforms {
	color: vec4f,
	offset: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn vertex(v: Vertex3D) -> VertexOut3D {
	var out: VertexOut3D;
	out.clip_pos = vec4f(v.position, 1.0) + u.offset;
	out.world_pos = v.position;
	out.world_norm = v.normal;
	out.uv = v.uv;
	out.color = v.color;
	out.extra = vec4f(0.0);
	return out;
}

fn fragment(v: Fragment3D) -> vec4f {
	return u.color;
}
`))
	if err != nil {
		t.Fatalf("CompileUser3D: %v", err)
	}
	if desc := prog3D.Descriptor(); !desc.Is3D || !desc.VertexReadsUserUniforms {
		t.Fatalf("expected Is3D && VertexReadsUserUniforms, got %+v", desc)
	}

	if !caps.Supports3D {
		// On backends without CapFlagSupports3D yet, 3D entry points must return ErrUnsupported.
		if _, err := g.NewDepthImage(8, 8, graphicsdriver.PixelFormatRGBA8); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("NewDepthImage without 3D support = %v, want ErrUnsupported", err)
		}
		if _, err := g.NewShader(prog3D.Descriptor()); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("NewShader(3D) without 3D support = %v, want ErrUnsupported", err)
		}
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		img, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
		if err != nil {
			t.Fatal(err)
		}
		defer img.Dispose()
		prog2D, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
		if err != nil {
			t.Fatal(err)
		}
		sh2D, err := g.NewShader(prog2D.Descriptor())
		if err != nil {
			t.Fatal(err)
		}
		defer sh2D.Dispose()
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		u := drivertest.MakeInternalUniforms(prog2D, 8, 8, g.FlipsY())
		err = g.DrawTriangles(img, srcs, sh2D, []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: 6}}, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{DepthTest: graphicsdriver.DepthLess}, u, graphicsdriver.UniformVersions{Internal: 1})
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("DrawTriangles(RenderState) without 3D support = %v, want ErrUnsupported", err)
		}
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Backend advertises CapFlagSupports3D: exercise full 3D pipeline.
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	depthImg, err := g.NewDepthImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewDepthImage: %v", err)
	}
	plainImg, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage: %v", err)
	}
	sh3D, err := g.NewShader(prog3D.Descriptor())
	if err != nil {
		t.Fatalf("NewShader(3D): %v", err)
	}

	// Non-depth image ClearDepth is a no-op.
	if err := plainImg.ClearDepth(0.5, image.Rect(0, 0, 8, 8)); err != nil {
		t.Fatalf("ClearDepth on non-depth image: %v", err)
	}
	// Invalid depth values are rejected locally.
	if err := depthImg.ClearDepth(1.5, image.Rect(0, 0, 8, 8)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ClearDepth(1.5) = %v, want ErrInvalidArgument", err)
	}
	if err := depthImg.ClearDepth(float32(math.NaN()), image.Rect(0, 0, 8, 8)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ClearDepth(NaN) = %v, want ErrInvalidArgument", err)
	}
	// Empty and out-of-bounds-clamped rects succeed.
	if err := depthImg.ClearDepth(0.5, image.Rect(20, 20, 30, 30)); err != nil {
		t.Fatalf("ClearDepth(disjoint rect): %v", err)
	}
	if err := depthImg.ClearDepth(1.0, image.Rect(-4, -4, 8, 8)); err != nil {
		t.Fatalf("ClearDepth(clamped): %v", err)
	}

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, -1, -1, 1, 1, 0, 0, 8, 8, 1, 1, 1, 1)
	is := graphics.QuadIndices()
	if err := g.SetVertices(vs, is); err != nil {
		t.Fatal(err)
	}
	u := make([]uint32, InternalUniformDwords+uint32(prog3D.UniformDwordCount))
	u[InternalUniformDwords+0] = math.Float32bits(0)
	u[InternalUniformDwords+1] = math.Float32bits(1)
	u[InternalUniformDwords+2] = math.Float32bits(0)
	u[InternalUniformDwords+3] = math.Float32bits(1)

	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(is)}}
	rs := graphicsdriver.RenderState{
		DepthTest:  graphicsdriver.DepthLessEqual,
		DepthWrite: true,
		CullMode:   graphicsdriver.CullBack,
	}
	if err := g.DrawTriangles(depthImg, srcs, sh3D, regions, 0, graphicsdriver.BlendCopy, rs, u, graphicsdriver.UniformVersions{Internal: 1, User: 1}); err != nil {
		t.Fatalf("DrawTriangles(3D): %v", err)
	}
	sh3D.Dispose()
	plainImg.Dispose()
	depthImg.Dispose()
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(3D): %v", err)
	}

	st, err := g.DebugStats()
	if err != nil {
		t.Fatal(err)
	}
	if st.LiveImages != 0 || st.LiveShaders != 0 {
		t.Fatalf("unexpected live handles after 3D test: %+v", st)
	}
}

// TestTrimReacquiresSharedArenaOnFirstBeginAndIntermediateLoop verifies Neon MAJOR-5:
// after Trim() clears g.shared, the very next Begin() lazily re-acquires the shared upload
// arena so both the first post-Trim frame and headless FlushIntermediate / ReadPixels loops
// immediately regain zero-copy shared arena uploads.
func TestTrimReacquiresSharedArenaOnFirstBeginAndIntermediateLoop(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	if err := g.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = true immediately after Trim, want false")
	}

	// First Begin() after Trim must immediately re-acquire the shared arena before any End().
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin after Trim: %v", err)
	}
	wantShared := g.Caps().Flags&CapFlagSharedUploadArena != 0
	if got := g.SharedUploadArenaActive(); got != wantShared {
		t.Fatalf("SharedUploadArenaActive() immediately after first Begin() = %v, want %v", got, wantShared)
	}

	// Headless FlushIntermediate + ReadPixels loop (never calling FlushModeEndFrame / Present)
	// must keep the shared arena active after a second Trim().
	img, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}

	if err := g.Trim(); err != nil {
		t.Fatalf("second Trim: %v", err)
	}
	if g.SharedUploadArenaActive() {
		t.Fatalf("SharedUploadArenaActive() = true immediately after second Trim, want false")
	}

	pix := make([]byte, 8*8*4)
	got := make([]byte, len(pix))
	for iter := range 3 {
		for i := range pix {
			pix[i] = byte((iter*31 + i) & 0xff)
		}
		if err := g.Begin(); err != nil {
			t.Fatalf("iter %d Begin: %v", iter, err)
		}
		if active := g.SharedUploadArenaActive(); active != wantShared {
			t.Fatalf("iter %d SharedUploadArenaActive() after Begin = %v, want %v", iter, active, wantShared)
		}
		if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
			t.Fatalf("iter %d WritePixels: %v", iter, err)
		}
		if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
			t.Fatalf("iter %d ReadPixels: %v", iter, err)
		}
		if !bytes.Equal(got, pix) {
			t.Fatalf("iter %d ReadPixels mismatch", iter)
		}
		if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("iter %d End(FlushModeIntermediate): %v", iter, err)
		}
	}

	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	img.Dispose()
	if err := g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
}

// TestDebugStatsConcurrentClose verifies Neon MINOR-1: concurrent DebugStats() and Close()
// synchronize via devMu without data races or UAF.
func TestDebugStatsConcurrentClose(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 64 {
				_, err := g.DebugStats()
				if err != nil && !errors.Is(err, ErrClosed) {
					t.Errorf("unexpected DebugStats error during Close: %v", err)
					return
				}
			}
		}()
	}
	close(start)
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	if _, err := g.DebugStats(); !errors.Is(err, ErrClosed) {
		t.Fatalf("DebugStats after Close = %v, want ErrClosed", err)
	}
}

// TestSetVerticesRejectsOutOfRangeIndex verifies that the native driver rejects an index past
// the last vertex in Pass 1 with ErrInvalidArgument, instead of letting the GPU fetch outside
// the vertex buffer. The Go encoder passes indices through unchecked (ggfx.Image.DrawTriangles
// checks the caller's, but nothing checks them after batching), so this is the last line of
// defense against an index bug in Go. The device stays usable.
func TestSetVerticesRejectsOutOfRangeIndex(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	src, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		sh.Dispose()
		src.Dispose()
		dst.Dispose()
		if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatalf("End cleanup: %v", err)
		}
	}()

	vs := make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(vs, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	good := graphics.QuadIndices()
	bad := []uint32{0, 1, 2, 1, 2, 4} // 4 vertices: index 4 is one past the last
	uniforms := drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	regions := []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(good)}}

	frame := func(t *testing.T, shared bool, indices []uint32) error {
		t.Helper()
		if err := g.Begin(); err != nil {
			t.Fatal(err)
		}
		cur := g.ring.cur()
		cur.forceHeap = !shared
		if err := g.SetVertices(vs, indices); err != nil {
			t.Fatal(err)
		}
		cmd := (*CmdSetVertices)(unsafe.Pointer(&cur.cmdBytes()[0]))
		if gotShared := cmd.Hdr.Flags&VerticesFlagSharedArena != 0; gotShared != shared {
			t.Fatalf("SET_VERTICES shared = %v, want %v", gotShared, shared)
		}
		if err := g.DrawTriangles(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
			t.Fatal(err)
		}
		return g.End(graphicsdriver.FlushModeEndFrame)
	}

	for _, shared := range []bool{false, true} {
		name := map[bool]string{false: "host", true: "shared"}[shared]
		t.Run(name, func(t *testing.T) {
			if shared {
				if g.Caps().Flags&CapFlagSharedUploadArena == 0 {
					t.Skip("backend does not advertise CapFlagSharedUploadArena")
				}
				// Shared indices are checked only where the backend lets the CPU read its
				// arena cheaply (null, and Metal's shared-storage arena); an unchecked
				// out-of-range index must not reach a real GPU.
				if b := g.Caps().Backend; b != BackendNull && b != BackendMetal {
					t.Skip("shared-arena index check is not enabled for this backend")
				}
			}
			if err := frame(t, shared, bad); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("End with out-of-range index = %v, want ErrInvalidArgument", err)
			}
			if err := frame(t, shared, good); err != nil {
				t.Fatalf("End with valid indices after rejection = %v", err)
			}
		})
	}
}
