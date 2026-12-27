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
	"fmt"
	"image"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/graphicsdriver/drivertest"
	"github.com/ironpark/ggfx/internal/shader"
)

// batchRollbackReporter and deviceLostReporter are the error interfaces graphicscommand checks.
type batchRollbackReporter interface{ BatchRolledBack() bool }
type deviceLostReporter interface{ IsDeviceLost() bool }

func rolledBack(err error) bool {
	var r batchRollbackReporter
	return errors.As(err, &r) && r.BatchRolledBack()
}

func deviceLost(err error) bool {
	var d deviceLostReporter
	return errors.As(err, &d) && d.IsDeviceLost()
}

func TestStatusErrorBatchRolledBack(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantRolledBack bool
		wantDeviceLost bool
	}{
		{"submit rejected", submitError(StatusErrInvalidArgument, nil), true, false},
		{"submit out of memory", submitError(StatusErrOutOfMemory, nil), true, false},
		{"submit shader compile (pipeline)", submitError(StatusErrShaderCompile, nil), true, false},
		{"submit surface lost", submitError(StatusErrSurfaceLost, nil), true, false},
		{"submit device lost", submitError(StatusErrDeviceLost, nil), false, true},
		{"submit wrapped", fmt.Errorf("draw: %w", submitError(StatusErrMalformedBatch, nil)), true, false},
		{"create_shader compile", statusToError("create_shader", StatusErrShaderCompile, nil), false, false},
		{"present_on_main_thread", statusToError("present_on_main_thread", StatusErrSurfaceLost, nil), false, false},
		{"read_pixels", statusToError("read_pixels", StatusErrInternal, nil), false, false},
		{"read_pixels device lost", statusToError("read_pixels", StatusErrDeviceLost, nil), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rolledBack(tt.err); got != tt.wantRolledBack {
				t.Errorf("BatchRolledBack() = %v, want %v (err %v)", got, tt.wantRolledBack, tt.err)
			}
			if got := deviceLost(tt.err); got != tt.wantDeviceLost {
				t.Errorf("IsDeviceLost() = %v, want %v (err %v)", got, tt.wantDeviceLost, tt.err)
			}
		})
	}
	if submitError(StatusOK, nil) != nil {
		t.Errorf("submitError(StatusOK) != nil")
	}
}

type rollbackFixture struct {
	g        *Graphics
	prog     *shader.Program
	sh       graphicsdriver.Shader
	src, dst graphicsdriver.Image
	big      graphicsdriver.Image // 16x16 RGBA: one write is 1024 bytes
	quad     []float32
	uniforms []uint32
	region   []graphicsdriver.DstRegion
	green    []byte
}

// newRollbackFixture commits src (green), dst (red), big and a copy shader in a first frame.
func newRollbackFixture(t *testing.T) *rollbackFixture {
	t.Helper()
	g := newTestGraphics(t, Options{Slots: 2})
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	prog, err := shader.CompileUser(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe))
	if err != nil {
		t.Fatal(err)
	}
	f := &rollbackFixture{g: g, prog: prog}
	if err := g.Begin(); err != nil {
		t.Fatal(err)
	}
	if f.src, err = g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	if f.dst, err = g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	if f.big, err = g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8); err != nil {
		t.Fatal(err)
	}
	if f.sh, err = g.NewShader(prog.Descriptor()); err != nil {
		t.Fatal(err)
	}
	f.green = bytes.Repeat([]byte{0x00, 0xff, 0x00, 0xff}, 8*8)
	red := bytes.Repeat([]byte{0xff, 0x00, 0x00, 0xff}, 8*8)
	if err := f.src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: f.green, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.dst.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: red, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End setup frame: %v", err)
	}
	f.quad = make([]float32, 4*graphics.VertexFloatCount)
	graphics.QuadVerticesFromDstAndSrc(f.quad, 0, 0, 8, 8, 0, 0, 8, 8, 1, 1, 1, 1)
	f.uniforms = drivertest.MakeInternalUniforms(prog, 8, 8, g.FlipsY())
	f.region = []graphicsdriver.DstRegion{{Region: image.Rect(0, 0, 8, 8), IndexCount: len(graphics.QuadIndices())}}
	return f
}

func (f *rollbackFixture) draw(src graphicsdriver.Image) error {
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src
	return f.g.DrawTriangles(f.dst, srcs, f.sh, f.region, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, f.uniforms, graphicsdriver.UniformVersions{Internal: 1})
}

// failEarlySubmit encodes a draw the native Pass 1 rejects (src == dst), then a write that does not
// fit in the rest of the slot, so WritePixels submits the batch early, mid-flush, and returns its
// error.
func (f *rollbackFixture) failEarlySubmit(t *testing.T) error {
	t.Helper()
	for i := range f.g.ring.n {
		f.g.ring.slots[i].maxPayload = 1024
	}
	t.Cleanup(func() {
		for i := range f.g.ring.n {
			f.g.ring.slots[i].maxPayload = 0
		}
	})
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	if err := f.draw(f.dst); err != nil {
		t.Fatalf("encoding the self-sampling draw: %v", err)
	}
	pix := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 16*16)
	return f.big.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: pix, Region: image.Rect(0, 0, 16, 16)}})
}

// TestEarlySubmitFailureReportsRollback checks that a submission a command makes early, before End,
// returns an error that reports the rolled-back batch, which graphicscommand needs to invalidate the
// images written or copied before that command.
func TestEarlySubmitFailureReportsRollback(t *testing.T) {
	f := newRollbackFixture(t)
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	err := f.failEarlySubmit(t)
	if err == nil {
		t.Fatal("WritePixels after a rejected draw: got nil, want the early submission's error")
	}
	if !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("early submission error = %v, want ErrInvalidArgument", err)
	}
	if !rolledBack(err) {
		t.Errorf("early submission error %v: BatchRolledBack() = false, want true", err)
	}
	if deviceLost(err) {
		t.Errorf("early submission error %v: IsDeviceLost() = true, want false", err)
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End after a rolled-back early submission: %v", err)
	}
}

// TestDrawAfterFailedSubmitNeedsVertices checks that a draw following a failed submission, whose
// vertices went with the discarded batch, fails alone instead of drawing with an older binding the
// native driver kept (Pass 1 rejection mutates nothing) or failing the next batch.
func TestDrawAfterFailedSubmitNeedsVertices(t *testing.T) {
	f := newRollbackFixture(t)

	// Commit a binding natively, as an earlier intermediate flush of the frame would.
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End intermediate: %v", err)
	}

	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := f.failEarlySubmit(t); !rolledBack(err) {
		t.Fatalf("early submission error = %v, want one reporting BatchRolledBack", err)
	}
	// The draw graphicscommand runs next in the same vertex chunk, without SetVertices.
	err := f.draw(f.src)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("draw after the failed submission = %v, want ErrInvalidArgument", err)
	}
	if rolledBack(err) || deviceLost(err) {
		t.Errorf("draw after the failed submission = %v: reports rollback %v, device lost %v; want neither", err, rolledBack(err), deviceLost(err))
	}
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatalf("End after the rejected draw: %v", err)
	}

	// Quads go the same way.
	if f.g.SupportsInstancedQuads() {
		if err := f.g.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := f.failEarlySubmit(t); !rolledBack(err) {
			t.Fatalf("early submission error = %v, want one reporting BatchRolledBack", err)
		}
		var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
		srcs[0] = f.src
		qerr := f.g.DrawQuads(f.dst, srcs, f.sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 8, 8), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, f.uniforms, graphicsdriver.UniformVersions{Internal: 1})
		if !errors.Is(qerr, ErrInvalidArgument) {
			t.Fatalf("DrawQuads after the failed submission = %v, want ErrInvalidArgument", qerr)
		}
		if err := f.g.End(graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatalf("End after the rejected quads draw: %v", err)
		}
	}

	// Setting the vertices again makes draws work.
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	if err := f.draw(f.src); err != nil {
		t.Fatalf("draw after SetVertices again: %v", err)
	}
	got := make([]byte, 8*8*4)
	if err := f.dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if f.g.Caps().Backend != BackendNull && !bytes.Equal(got, f.green) {
		t.Fatalf("dst = %v..., want green %v...", got[:4], f.green[:4])
	}
}

// TestShaderSurvivesFailedBatch checks that a shader created while a batch is open is not rolled
// back with it: ggfx_create_shader is a synchronous call outside every batch (ABI v3 has no
// OP_NEW_SHADER), so the shader does not report CreateFailed and draws in the next batch.
func TestShaderSurvivesFailedBatch(t *testing.T) {
	f := newRollbackFixture(t)
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	sh, err := f.g.NewShader(f.prog.Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Dispose()
	if _, ok := sh.(interface{ CreateFailed() bool }); ok {
		t.Fatal("zigdriver.Shader reports CreateFailed, but its creation is never part of a batch")
	}
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	if err := f.draw(f.dst); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); !rolledBack(err) {
		t.Fatalf("End of the rejected batch = %v, want one reporting BatchRolledBack", err)
	}

	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = f.src
	if err := f.g.DrawTriangles(f.dst, srcs, sh, f.region, 0, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, f.uniforms, graphicsdriver.UniformVersions{Internal: 1}); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8*8*4)
	if err := f.dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatalf("drawing with a shader created during a rolled-back batch: %v", err)
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if f.g.Caps().Backend != BackendNull && !bytes.Equal(got, f.green) {
		t.Fatalf("dst = %v..., want green %v...", got[:4], f.green[:4])
	}
}

// badFragmentSource is a ShaderSource whose fragment stage does not compile.
type badFragmentSource struct {
	graphicsdriver.ShaderSource
	code []byte
}

func (s badFragmentSource) FragmentStage(graphicsdriver.ShaderTarget) (graphicsdriver.ShaderStageCode, error) {
	return graphicsdriver.ShaderStageCode{Code: s.code, EntryPoint: "fs_main"}, nil
}

// TestShaderCompileFailureDoesNotFailBatch checks that a shader the backend cannot compile fails
// its NewShader alone: the open batch, with an image creation and a pixel write, still commits.
func TestShaderCompileFailureDoesNotFailBatch(t *testing.T) {
	f := newRollbackFixture(t)
	desc := *f.prog.Descriptor()
	// The null backend does not compile; it rejects empty code, the one failure it has.
	var code []byte
	if f.g.Caps().Backend != BackendNull {
		code = []byte("this is not a shader {")
	}
	desc.Source = badFragmentSource{ShaderSource: desc.Source, code: code}

	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	img, err := f.g.NewImage(8, 8, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Dispose()
	if err := img.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: f.green, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	_, err = f.g.NewShader(&desc)
	if err == nil {
		t.Fatal("NewShader with a fragment stage that does not compile: got nil error")
	}
	if f.g.Caps().Backend != BackendNull && !errors.Is(err, ErrShaderCompile) {
		t.Errorf("NewShader error = %v, want ErrShaderCompile", err)
	}
	if rolledBack(err) || deviceLost(err) {
		t.Errorf("NewShader error = %v: reports rollback %v, device lost %v; want neither", err, rolledBack(err), deviceLost(err))
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End after a failed NewShader: %v", err)
	}
	if img.(*Image).CreateFailed() {
		t.Fatal("image created in the batch of a failed NewShader reports CreateFailed")
	}

	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 8*8*4)
	if err := img.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(0, 0, 8, 8)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, f.green) {
		t.Fatalf("pixels written in the batch of a failed NewShader = %v..., want %v...", got[:4], f.green[:4])
	}
}

// Regression test for [zig_bridge_core-B8]: when a batch fails Pass 1 after Begin() encoded
// OP_SET_DAMAGE and cleared Surface.damageDirty, retireBatch must re-mark live surfaces dirty so
// the next Begin() re-emits their damage rects (including full-damage nil resets).
func TestSetDamageRestoredOnPass1Failure(t *testing.T) {
	f := newRollbackFixture(t)

	// Register a synthetic damage-capable surface on g to inspect OP_SET_DAMAGE re-emission
	// independently of window-system surface creation.
	s := &Surface{
		g:    f.g,
		id:   0x1234,
		caps: SurfaceCaps{Flags: SurfaceCapFlagDamage},
	}
	f.g.surfacesMu.Lock()
	f.g.surfaces = append(f.g.surfaces, s)
	f.g.surfacesMu.Unlock()
	t.Cleanup(func() {
		f.g.surfacesMu.Lock()
		for i, existing := range f.g.surfaces {
			if existing == s {
				f.g.surfaces = append(f.g.surfaces[:i], f.g.surfaces[i+1:]...)
				break
			}
		}
		f.g.surfacesMu.Unlock()
	})

	wantRect := image.Rect(1, 2, 10, 12)
	s.SetDamage([]image.Rectangle{wantRect})
	if !s.damageDirty {
		t.Fatal("damageDirty = false after SetDamage")
	}

	// Begin encodes OP_SET_DAMAGE and clears damageDirty.
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	if s.damageDirty {
		t.Fatal("damageDirty still true immediately after Begin")
	}
	// Fail Pass 1 (unknown surface handle in OP_SET_DAMAGE or self-sampling draw).
	if err := f.g.SetVertices(f.quad, graphics.QuadIndices()); err != nil {
		t.Fatal(err)
	}
	if err := f.draw(f.dst); err != nil {
		t.Fatal(err)
	}
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); !rolledBack(err) {
		t.Fatalf("End of Pass-1-failing batch = %v, want rollback error", err)
	}

	// After rollback, damageDirty MUST be restored to true.
	if !s.damageDirty {
		t.Fatal("damageDirty was lost after Pass 1 batch failure")
	}

	// Next Begin() must re-encode OP_SET_DAMAGE with wantRect.
	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	cur := f.g.ring.cur()
	if cur.cmdCount == 0 {
		t.Fatal("expected Begin() after rollback to re-encode OP_SET_DAMAGE")
	}
	cmd := (*CmdSetDamage)(unsafe.Pointer(&cur.cmdBytes()[0]))
	if cmd.Hdr.Op != OpSetDamage || cmd.SurfaceHandle != s.id || cmd.Count != 1 {
		t.Fatalf("re-emitted cmd = %+v, want OpSetDamage surface=%#x count=1", *cmd, s.id)
	}
	recRect := *(*Rect)(unsafe.Pointer(&cur.cmdBytes()[unsafe.Sizeof(CmdSetDamage{})]))
	if recRect != (Rect{X0: 1, Y0: 2, X1: 10, Y1: 12}) {
		t.Fatalf("re-emitted damage rect = %+v, want (1,2)-(10,12)", recRect)
	}

	// Also test full-damage (nil) restoration and disposed surface suppression.
	s.SetDamage(nil)
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); !rolledBack(err) {
		t.Fatalf("second rejected End = %v, want rollback error", err)
	}
	if !s.damageDirty || !s.damageFull {
		t.Fatalf("full damage state after rollback: dirty=%v full=%v, want true, true", s.damageDirty, s.damageFull)
	}

	if err := f.g.Begin(); err != nil {
		t.Fatal(err)
	}
	cur = f.g.ring.cur()
	fullCmd := (*CmdSetDamage)(unsafe.Pointer(&cur.cmdBytes()[0]))
	if fullCmd.Hdr.Op != OpSetDamage || fullCmd.Count != DamageFull {
		t.Fatalf("re-emitted full damage cmd = %+v, want DamageFull", *fullCmd)
	}
	// Mark s disposed before rollback: disposed surfaces must NOT be re-marked dirty.
	s.disposed.Store(true)
	if err := f.g.End(graphicsdriver.FlushModeIntermediate); !rolledBack(err) {
		t.Fatalf("third rejected End = %v, want rollback error", err)
	}
	if s.damageDirty {
		t.Fatal("disposed surface was re-marked damageDirty on rollback")
	}
}
