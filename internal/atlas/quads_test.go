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

package atlas_test

import (
	"bytes"
	"image"
	"image/color"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
)

func TestDrawQuadsAndInstancesCoalescedRuns(t *testing.T) {
	red := color.RGBA{R: 0xff, G: 0x10, B: 0x20, A: 0xff}
	green := color.RGBA{R: 0x10, G: 0xff, B: 0x30, A: 0xff}
	blue := color.RGBA{R: 0x20, G: 0x30, B: 0xff, A: 0xff}

	// srcA and srcB share one source page; srcC is on a separate page (and unmanaged has origin (0,0)).
	srcA := makeSolidAtlasImage(t, 4, 4, red)
	srcB := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
	defer srcB.Deallocate()
	srcB.AllocateOnBackendOfForTesting(srcA)
	greenPix := bytes.Repeat([]byte{green.R, green.G, green.B, green.A}, 16)
	srcB.WritePixels(render.GraphicsDriver(), greenPix, image.Rect(0, 0, 4, 4))

	srcC := atlas.NewImage(4, 4, atlas.ImageTypeUnmanaged)
	defer srcC.Deallocate()
	bluePix := bytes.Repeat([]byte{blue.R, blue.G, blue.B, blue.A}, 16)
	srcC.WritePixels(render.GraphicsDriver(), bluePix, image.Rect(0, 0, 4, 4))

	// Build 24 quads across coalesced same-source runs (6x srcA, 6x srcB, 6x srcC, 6x srcA)
	// so each run exercises coalesced translation (including SIMD thresholds).
	const count = 24
	const dstW, dstH = count * 4, 4
	srcs := make([]*atlas.Image, count)
	want := make([]color.RGBA, count)
	regs := make([]image.Rectangle, count)
	sr4 := image.Rect(0, 0, 4, 4)
	for i := range count {
		switch {
		case i < 6:
			srcs[i], want[i], regs[i] = srcA, red, sr4
		case i < 12:
			srcs[i], want[i], regs[i] = srcB, green, sr4
		case i < 18:
			srcs[i], want[i], regs[i] = srcC, blue, image.Rectangle{} // empty srcRegion -> whole texture
		default:
			srcs[i], want[i], regs[i] = srcA, red, sr4
		}
	}

	for _, dstType := range []atlas.ImageType{atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged} {
		dstQuads := atlas.NewImage(dstW, dstH, dstType)
		defer dstQuads.Deallocate()
		dstInst := atlas.NewImage(dstW, dstH, dstType)
		defer dstInst.Deallocate()

		vs := make([]float32, count*4*graphics.VertexFloatCount)
		qs := make([]graphics.QuadInstance, count)
		for i := range count {
			x := float32(i * 4)
			graphics.QuadVerticesFromDstAndSrc(vs[i*4*graphics.VertexFloatCount:], x, 0, x+4, 4, 0, 0, 4, 4, 1, 1, 1, 1)
			qs[i] = graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, x, 0, 1, 1, 1, 1)
		}

		dr := image.Rect(0, 0, dstW, dstH)
		dstQuads.DrawQuads(srcs, vs, graphicsdriver.BlendCopy, dr, regs, atlas.NearestFilterShader())
		dstInst.DrawQuadInstances(srcs, qs, graphicsdriver.BlendCopy, dr, regs, atlas.NearestFilterShader())

		for i := range count {
			cx := i*4 + 2
			if got := readAtlasPixel(t, dstQuads, cx, 2); got != want[i] {
				t.Errorf("DrawQuads dstType=%d quad=%d: got %v, want %v", dstType, i, got, want[i])
			}
			if got := readAtlasPixel(t, dstInst, cx, 2); got != want[i] {
				t.Errorf("DrawQuadInstances dstType=%d quad=%d: got %v, want %v", dstType, i, got, want[i])
			}
		}
	}
}

func TestDrawQuadsAndInstancesTouchHazardWithDedupAndEmptyRegions(t *testing.T) {
	red := color.RGBA{R: 0xff, G: 0x00, B: 0x00, A: 0xff}
	green := color.RGBA{R: 0x00, G: 0xff, B: 0x00, A: 0xff}
	blue := color.RGBA{R: 0x00, G: 0x00, B: 0xff, A: 0xff}

	redPix := bytes.Repeat([]byte{red.R, red.G, red.B, red.A}, 16)
	greenPix := bytes.Repeat([]byte{green.R, green.G, green.B, green.A}, 16)
	bluePix := bytes.Repeat([]byte{blue.R, blue.G, blue.B, blue.A}, 16)

	for _, emptyMid := range []bool{false, true} {
		// Two images sharing one source page; first gets red, second gets green.
		srcA := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
		defer srcA.Deallocate()
		srcA.AllocateOnNewSourcePageForTesting()
		srcB := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
		defer srcB.Deallocate()
		srcB.AllocateOnBackendOfForTesting(srcA)

		g := render.GraphicsDriver()
		srcA.WritePixels(g, redPix, image.Rect(0, 0, 4, 4))
		srcB.WritePixels(g, greenPix, image.Rect(0, 0, 4, 4))

		dst := atlas.NewImage(16, 4, atlas.ImageTypeRegular)
		defer dst.Deallocate()

		sr4 := image.Rect(0, 0, 4, 4)
		regB := sr4
		if emptyMid {
			regB = image.Rectangle{}
		}
		srcs := []*atlas.Image{srcA, srcA, srcB, srcB}
		regs := []image.Rectangle{sr4, sr4, regB, sr4}
		qs := []graphics.QuadInstance{
			graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 0, 0, 1, 1, 1, 1),
			graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 4, 0, 1, 1, 1, 1),
			graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 8, 0, 1, 1, 1, 1),
			graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 12, 0, 1, 1, 1, 1),
		}
		dst.DrawQuadInstances(srcs, qs, graphicsdriver.BlendCopy, image.Rect(0, 0, 16, 4), regs, atlas.NearestFilterShader())

		// Overwrite both sources with blue immediately after the draw; Touch must prevent
		// these writes from being hoisted ahead of DrawQuadInstances.
		srcA.WritePixels(g, bluePix, image.Rect(0, 0, 4, 4))
		srcB.WritePixels(g, bluePix, image.Rect(0, 0, 4, 4))

		if got := readAtlasPixel(t, dst, 2, 2); got != red {
			t.Errorf("emptyMid=%v quad 0: got %v, want %v", emptyMid, got, red)
		}
		if got := readAtlasPixel(t, dst, 6, 2); got != red {
			t.Errorf("emptyMid=%v quad 1: got %v, want %v", emptyMid, got, red)
		}
		if got := readAtlasPixel(t, dst, 10, 2); got != green {
			t.Errorf("emptyMid=%v quad 2: got %v, want %v", emptyMid, got, green)
		}
		if got := readAtlasPixel(t, dst, 14, 2); got != green {
			t.Errorf("emptyMid=%v quad 3: got %v, want %v", emptyMid, got, green)
		}
	}
}

func TestDrawSameSourceQuadInstancesInFrameAndDeferred(t *testing.T) {
	red := color.RGBA{R: 0xff, G: 0x40, B: 0x20, A: 0xff}
	src := makeSolidAtlasImage(t, 4, 4, red)

	// No-ops for empty quads and nil src.
	dstNoop := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer dstNoop.Deallocate()
	dstNoop.DrawSameSourceQuadInstances(src, nil, graphicsdriver.BlendCopy, image.Rect(0, 0, 8, 8), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())
	dstNoop.DrawSameSourceQuadInstances(nil, []graphics.QuadInstance{graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 0, 0, 1, 1, 1, 1)}, graphicsdriver.BlendCopy, image.Rect(0, 0, 8, 8), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())

	// In-frame test for both atlased (non-zero origin) and unmanaged (zero origin) destinations.
	const count = 20
	for _, dstType := range []atlas.ImageType{atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged} {
		dst := atlas.NewImage(count*4, 4, dstType)
		defer dst.Deallocate()

		qs := make([]graphics.QuadInstance, count)
		for i := range qs {
			qs[i] = graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, float32(i*4), 0, 1, 1, 1, 1)
		}
		dst.DrawSameSourceQuadInstances(src, qs, graphicsdriver.BlendCopy, image.Rect(0, 0, count*4, 4), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())

		for i := range count {
			if got := readAtlasPixel(t, dst, i*4+2, 2); got != red {
				t.Fatalf("in-frame dstType=%d quad=%d: got %v, want %v", dstType, i, got, red)
			}
		}
	}

	// Self-draw must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("DrawSameSourceQuadInstances with dst == src did not panic")
			}
		}()
		qs := []graphics.QuadInstance{graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 0, 0, 1, 1, 1, 1)}
		src.DrawSameSourceQuadInstances(src, qs, graphicsdriver.BlendCopy, image.Rect(0, 0, 4, 4), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())
	}()

	// Out-of-frame deferred test: mutate caller slice immediately after call, then flush via BeginFrame.
	dstDef := atlas.NewImage(count*4, 4, atlas.ImageTypeRegular)
	defer dstDef.Deallocate()
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	reopened := false
	defer func() {
		if !reopened {
			atlas.DiscardDeferred()
			if err := render.BeginFrame(); err != nil {
				t.Errorf("BeginFrame cleanup: %v", err)
			}
		}
	}()

	qs := make([]graphics.QuadInstance, count)
	for i := range qs {
		qs[i] = graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, float32(i*4), 0, 1, 1, 1, 1)
	}
	dstDef.DrawSameSourceQuadInstances(src, qs, graphicsdriver.BlendCopy, image.Rect(0, 0, count*4, 4), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())
	clear(qs) // reuse/clobber caller scratch immediately

	// Also verify no-op paths while !inFrame do not fail.
	dstDef.DrawSameSourceQuadInstances(src, nil, graphicsdriver.BlendCopy, image.Rect(0, 0, 4, 4), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())
	dstDef.DrawSameSourceQuadInstances(nil, make([]graphics.QuadInstance, 1), graphicsdriver.BlendCopy, image.Rect(0, 0, 4, 4), image.Rect(0, 0, 4, 4), atlas.NearestFilterShader())

	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	for i := range count {
		if got := readAtlasPixel(t, dstDef, i*4+2, 2); got != red {
			t.Fatalf("deferred quad=%d: got %v, want %v", i, got, red)
		}
	}
}

func TestReadPixelsMulti(t *testing.T) {
	g := render.GraphicsDriver()

	// Empty regions returns true, nil.
	emptyImg := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer emptyImg.Deallocate()
	if ok, err := emptyImg.ReadPixelsMulti(g, nil, nil); !ok || err != nil {
		t.Fatalf("ReadPixelsMulti(nil, nil) = (%v, %v), want (true, nil)", ok, err)
	}

	// Unallocated image clears dst buffers to zero.
	dst0 := bytes.Repeat([]byte{0xaa}, 4*2*2)
	dst1 := bytes.Repeat([]byte{0xbb}, 4*3*2)
	if ok, err := emptyImg.ReadPixelsMulti(g, []image.Rectangle{image.Rect(0, 0, 2, 2), image.Rect(4, 4, 7, 6)}, [][]byte{dst0, dst1}); !ok || err != nil {
		t.Fatalf("ReadPixelsMulti unallocated = (%v, %v), want (true, nil)", ok, err)
	}
	if !bytes.Equal(dst0, make([]byte, len(dst0))) || !bytes.Equal(dst1, make([]byte, len(dst1))) {
		t.Fatalf("ReadPixelsMulti unallocated did not zero dsts")
	}

	// Mismatched slice lengths panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("ReadPixelsMulti with len(regions) != len(dsts) did not panic")
			}
		}()
		_, _ = emptyImg.ReadPixelsMulti(g, []image.Rectangle{image.Rect(0, 0, 1, 1)}, nil)
	}()

	// Wrong dst buffer length panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("ReadPixelsMulti with wrong dst length did not panic")
			}
		}()
		_, _ = emptyImg.ReadPixelsMulti(g, []image.Rectangle{image.Rect(0, 0, 2, 2)}, [][]byte{make([]byte, 3)})
	}()

	// Single and multi-region RGBA8 (regular + unmanaged).
	for _, typ := range []atlas.ImageType{atlas.ImageTypeRegular, atlas.ImageTypeUnmanaged} {
		const w, h = 12, 10
		img := atlas.NewImage(w, h, typ)
		defer img.Deallocate()

		srcPix := make([]byte, 4*w*h)
		for y := range h {
			for x := range w {
				off := 4 * (y*w + x)
				srcPix[off+0] = byte(x * 17)
				srcPix[off+1] = byte(y * 23)
				srcPix[off+2] = byte(x + y*13)
				srcPix[off+3] = 0xff
			}
		}
		img.WritePixels(g, srcPix, image.Rect(0, 0, w, h))

		regions := []image.Rectangle{
			image.Rect(0, 0, 4, 3),
			image.Rect(5, 2, 11, 8),
			image.Rect(2, 6, 6, 10),
		}
		dsts := make([][]byte, len(regions))
		for k, r := range regions {
			dsts[k] = make([]byte, 4*r.Dx()*r.Dy())
		}

		// Single-region call.
		singleDst := make([]byte, len(dsts[0]))
		if ok, err := img.ReadPixelsMulti(g, regions[:1], [][]byte{singleDst}); !ok || err != nil {
			t.Fatalf("RGBA8 single ReadPixelsMulti typ=%d: ok=%v err=%v", typ, ok, err)
		}

		// Multi-region call.
		if ok, err := img.ReadPixelsMulti(g, regions, dsts); !ok || err != nil {
			t.Fatalf("RGBA8 multi ReadPixelsMulti typ=%d: ok=%v err=%v", typ, ok, err)
		}
		if !bytes.Equal(singleDst, dsts[0]) {
			t.Fatalf("single vs multi region[0] mismatch")
		}
		for k, r := range regions {
			for y := r.Min.Y; y < r.Max.Y; y++ {
				for x := r.Min.X; x < r.Max.X; x++ {
					gotOff := 4 * ((y-r.Min.Y)*r.Dx() + (x - r.Min.X))
					wantOff := 4 * (y*w + x)
					if !bytes.Equal(dsts[k][gotOff:gotOff+4], srcPix[wantOff:wantOff+4]) {
						t.Fatalf("RGBA8 typ=%d region %d (%d,%d): got %v, want %v", typ, k, x, y, dsts[k][gotOff:gotOff+4], srcPix[wantOff:wantOff+4])
					}
				}
			}
		}
	}

	// Multi-region A8 on both native A8 and RGBA8 fallback backends.
	forEachA8Mode(t, func(t *testing.T, native bool) {
		const w, h = 10, 9
		img := atlas.NewImageWithFormat(w, h, atlas.ImageTypeRegular, graphicsdriver.PixelFormatA8)
		defer img.Deallocate()

		srcPix := make([]byte, w*h)
		for i := range srcPix {
			srcPix[i] = byte(i*19 + 5)
		}
		img.WritePixels(g, srcPix, image.Rect(0, 0, w, h))
		wantBackendFormat(t, img, native)

		regions := []image.Rectangle{
			image.Rect(0, 0, 3, 4),
			image.Rect(4, 1, 9, 6),
			image.Rect(1, 5, 10, 9),
		}
		dsts := make([][]byte, len(regions))
		for k, r := range regions {
			dsts[k] = make([]byte, r.Dx()*r.Dy())
		}
		if ok, err := img.ReadPixelsMulti(g, regions, dsts); !ok || err != nil {
			t.Fatalf("A8 ReadPixelsMulti native=%v: ok=%v err=%v", native, ok, err)
		}
		for k, r := range regions {
			for y := r.Min.Y; y < r.Max.Y; y++ {
				for x := r.Min.X; x < r.Max.X; x++ {
					got := dsts[k][(y-r.Min.Y)*r.Dx()+(x-r.Min.X)]
					want := srcPix[y*w+x]
					if got != want {
						t.Fatalf("A8 native=%v region %d (%d,%d): got %d, want %d", native, k, x, y, got, want)
					}
				}
			}
		}
	})

	// Out-of-frame ReadPixelsMulti: nil driver errors, valid driver flushes deferred writes and reads.
	t.Run("out of frame", func(t *testing.T) {
		img := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
		defer img.Deallocate()

		if err := render.EndFrame(); err != nil {
			t.Fatalf("EndFrame: %v", err)
		}
		defer func() {
			if err := render.BeginFrame(); err != nil {
				t.Errorf("BeginFrame cleanup: %v", err)
			}
		}()

		pix := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0xff}, 16)
		img.WritePixels(g, pix, image.Rect(0, 0, 4, 4))

		if ok, err := img.ReadPixelsMulti(nil, []image.Rectangle{image.Rect(0, 0, 2, 2)}, [][]byte{make([]byte, 16)}); ok || err == nil {
			t.Fatalf("ReadPixelsMulti(nil driver) while !inFrame = (%v, %v), want (false, err)", ok, err)
		}

		got0 := make([]byte, 16)
		got1 := make([]byte, 16)
		if ok, err := img.ReadPixelsMulti(g, []image.Rectangle{image.Rect(0, 0, 2, 2), image.Rect(2, 2, 4, 4)}, [][]byte{got0, got1}); !ok || err != nil {
			t.Fatalf("ReadPixelsMulti while !inFrame = (%v, %v), want (true, nil)", ok, err)
		}
		want := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0xff}, 4)
		if !bytes.Equal(got0, want) || !bytes.Equal(got1, want) {
			t.Fatalf("out-of-frame ReadPixelsMulti mismatch: got0=%x got1=%x want=%x", got0, got1, want)
		}
	})
}
