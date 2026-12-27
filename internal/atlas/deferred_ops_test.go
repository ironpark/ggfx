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
	"image"
	"image/color"
	"math"
	"runtime"
	"sync"
	"testing"
	"weak"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
	"github.com/ironpark/ggfx/internal/shader"
	etesting "github.com/ironpark/ggfx/internal/testing"
)

func makeSolidAtlasImage(t *testing.T, w, h int, c color.RGBA) *atlas.Image {
	t.Helper()
	img := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	t.Cleanup(func() { img.Deallocate() })
	pix := make([]byte, 4*w*h)
	for i := 0; i < len(pix); i += 4 {
		pix[i+0] = c.R
		pix[i+1] = c.G
		pix[i+2] = c.B
		pix[i+3] = c.A
	}
	img.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, w, h))
	return img
}

func readAtlasPixel(t *testing.T, img *atlas.Image, x, y int) color.RGBA {
	t.Helper()
	var pix [4]byte
	ok, err := img.ReadPixels(render.GraphicsDriver(), pix[:], image.Rect(x, y, x+1, y+1))
	if err != nil {
		t.Fatalf("ReadPixels(%d, %d): %v", x, y, err)
	}
	if !ok {
		t.Fatalf("ReadPixels(%d, %d) returned ok=false", x, y)
	}
	return color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: pix[3]}
}

func TestDeferredSliceMutationIsolation(t *testing.T) {
	const w, h = 16, 16
	red := color.RGBA{R: 0xff, G: 0x00, B: 0x00, A: 0xff}
	green := color.RGBA{R: 0x00, G: 0xff, B: 0x00, A: 0xff}
	blue := color.RGBA{R: 0x00, G: 0x00, B: 0xff, A: 0xff}
	yellow := color.RGBA{R: 0xff, G: 0xff, B: 0x00, A: 0xff}

	srcRed := makeSolidAtlasImage(t, 4, 4, red)
	srcGreen := makeSolidAtlasImage(t, 4, 4, green)
	srcBlue := makeSolidAtlasImage(t, 4, 4, blue)
	srcYellow := makeSolidAtlasImage(t, 4, 4, yellow)

	dstTri := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dstTri.Deallocate()
	dstUni := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dstUni.Deallocate()
	dstInst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dstInst.Deallocate()
	dstQuads := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dstQuads.Deallocate()
	dstPix := atlas.NewImage(4, 4, atlas.ImageTypeRegular)
	defer dstPix.Deallocate()

	uniformProg, err := shader.CompileUser([]byte(`
struct Uniforms {
	Color: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;
fn fragment(v: Vertex) -> vec4f {
	return u.Color;
}
`))
	if err != nil {
		t.Fatalf("CompileUser: %v", err)
	}
	uniformShader := atlas.NewShader(uniformProg, "uniform-color")
	defer uniformShader.Deallocate()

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

	// 1. DrawTriangles: mutate vertices and indices immediately after return.
	vs := quadVertices(4, 4, 2, 2, 1)
	is := []uint32{0, 1, 2, 1, 2, 3}
	dstTri.DrawTriangles(
		[graphics.ShaderSrcImageCount]*atlas.Image{srcRed},
		vs, is,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		image.Rect(0, 0, w, h),
		[graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 4, 4)},
		atlas.NearestFilterShader(), nil,
	)
	clear(vs)
	clear(is)

	// 2. DrawTriangles with uniforms: mutate uniforms immediately after return.
	uvs := quadVertices(4, 4, 0, 0, 1)
	uis := []uint32{0, 1, 2, 1, 2, 3}
	uniforms := []uint32{
		math.Float32bits(0.0),
		math.Float32bits(1.0),
		math.Float32bits(0.0),
		math.Float32bits(1.0),
	}
	dstUni.DrawTriangles(
		[graphics.ShaderSrcImageCount]*atlas.Image{},
		uvs, uis,
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		image.Rect(0, 0, w, h),
		[graphics.ShaderSrcImageCount]image.Rectangle{},
		uniformShader, uniforms,
	)
	uniforms[0] = math.Float32bits(1.0)
	uniforms[1] = math.Float32bits(0.0)
	clear(uvs)
	clear(uis)

	// 3. DrawQuadInstances: mutate srcs, quads, and srcRegions immediately after return.
	instSrcs := []*atlas.Image{srcGreen, srcBlue}
	instQuads := []graphics.QuadInstance{
		graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 0, 0, 1, 1, 1, 1),
		graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 8, 0, 1, 1, 1, 1),
	}
	instRegs := []image.Rectangle{image.Rect(0, 0, 4, 4), image.Rect(0, 0, 4, 4)}
	dstInst.DrawQuadInstances(instSrcs, instQuads, graphicsdriver.BlendCopy, image.Rect(0, 0, w, h), instRegs, atlas.NearestFilterShader())
	instSrcs[0], instSrcs[1] = srcRed, srcRed
	clear(instQuads)
	clear(instRegs)

	// 4. DrawQuads: mutate srcs, vertices, and srcRegions immediately after return.
	qSrcs := []*atlas.Image{srcYellow}
	qVerts := quadVertices(4, 4, 4, 4, 1)
	qRegs := []image.Rectangle{image.Rect(0, 0, 4, 4)}
	dstQuads.DrawQuads(qSrcs, qVerts, graphicsdriver.BlendCopy, image.Rect(0, 0, w, h), qRegs, atlas.NearestFilterShader())
	qSrcs[0] = srcRed
	clear(qVerts)
	clear(qRegs)

	// 5. WritePixels: mutate pix immediately after return.
	pix := make([]byte, 4*4*4)
	for i := 0; i < len(pix); i += 4 {
		pix[i+0], pix[i+1], pix[i+2], pix[i+3] = blue.R, blue.G, blue.B, blue.A
	}
	dstPix.WritePixels(render.GraphicsDriver(), pix, image.Rect(0, 0, 4, 4))
	clear(pix)

	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	if got := readAtlasPixel(t, dstTri, 3, 3); got != red {
		t.Errorf("DrawTriangles after caller slice mutation: got %v, want %v", got, red)
	}
	if got := readAtlasPixel(t, dstUni, 1, 1); got != green {
		t.Errorf("DrawTriangles uniforms after caller mutation: got %v, want %v", got, green)
	}
	if got := readAtlasPixel(t, dstInst, 1, 1); got != green {
		t.Errorf("DrawQuadInstances[0] after caller mutation: got %v, want %v", got, green)
	}
	if got := readAtlasPixel(t, dstInst, 9, 1); got != blue {
		t.Errorf("DrawQuadInstances[1] after caller mutation: got %v, want %v", got, blue)
	}
	if got := readAtlasPixel(t, dstQuads, 5, 5); got != yellow {
		t.Errorf("DrawQuads after caller mutation: got %v, want %v", got, yellow)
	}
	if got := readAtlasPixel(t, dstPix, 1, 1); got != blue {
		t.Errorf("WritePixels after caller mutation: got %v, want %v", got, blue)
	}
}

func TestDeferredFIFOOrdering(t *testing.T) {
	const w, h = 16, 16
	red := color.RGBA{R: 0xff, G: 0x00, B: 0x00, A: 0xff}
	green := color.RGBA{R: 0x00, G: 0xff, B: 0x00, A: 0xff}
	blue := color.RGBA{R: 0x00, G: 0x00, B: 0xff, A: 0xff}
	yellow := color.RGBA{R: 0xff, G: 0xff, B: 0x00, A: 0xff}

	srcRed := makeSolidAtlasImage(t, 4, 4, red)
	srcGreen := makeSolidAtlasImage(t, 4, 4, green)
	srcBlue := makeSolidAtlasImage(t, 4, 4, blue)
	srcYellow := makeSolidAtlasImage(t, 4, 4, yellow)

	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()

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

	dr := image.Rect(0, 0, w, h)
	sr4 := image.Rect(0, 0, 4, 4)

	// Step 1: WritePixels fills (0,0)-(16,16) with red.
	redPix := make([]byte, 4*w*h)
	for i := 0; i < len(redPix); i += 4 {
		redPix[i+0], redPix[i+1], redPix[i+2], redPix[i+3] = red.R, red.G, red.B, red.A
	}
	dst.WritePixels(render.GraphicsDriver(), redPix, dr)

	// Step 2: DrawTriangles paints green over (0,0)-(12,12).
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*atlas.Image{srcGreen},
		quadVertices(4, 4, 0, 0, 3),
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
		dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr4},
		atlas.NearestFilterShader(), nil,
	)

	// Step 3: DrawQuadInstances paints blue over (0,0)-(8,4).
	dst.DrawQuadInstances(
		[]*atlas.Image{srcBlue},
		[]graphics.QuadInstance{graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 2, 1, 0, 0, 1, 1, 1, 1)},
		graphicsdriver.BlendCopy, dr, []image.Rectangle{sr4}, atlas.NearestFilterShader(),
	)

	// Step 4: DrawQuad paints yellow over (0,0)-(4,4).
	dst.DrawQuad(
		srcYellow,
		graphics.QuadInstanceFromSrcAndScale(0, 0, 4, 4, 1, 1, 0, 0, 1, 1, 1, 1),
		graphicsdriver.BlendCopy, dr, sr4, atlas.NearestFilterShader(),
	)

	// Step 5: DrawQuads paints red over (0,0)-(2,2).
	var vs2 [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(vs2[:], 0, 0, 2, 2, 0, 0, 4, 4, 1, 1, 1, 1)
	dst.DrawQuads(
		[]*atlas.Image{srcRed},
		vs2[:],
		graphicsdriver.BlendCopy, dr, []image.Rectangle{sr4}, atlas.NearestFilterShader(),
	)

	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	// Each layer should be visible in its exposed strip in exact FIFO order.
	checks := []struct {
		x, y int
		want color.RGBA
		desc string
	}{
		{1, 1, red, "step 5 DrawQuads"},
		{3, 3, yellow, "step 4 DrawQuad"},
		{6, 2, blue, "step 3 DrawQuadInstances"},
		{10, 2, green, "step 2 DrawTriangles"},
		{14, 14, red, "step 1 WritePixels"},
	}
	for _, tc := range checks {
		if got := readAtlasPixel(t, dst, tc.x, tc.y); got != tc.want {
			t.Errorf("%s at (%d,%d): got %v, want %v", tc.desc, tc.x, tc.y, got, tc.want)
		}
	}
}

func TestDeferredFlushReleasesPointersForGC(t *testing.T) {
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

	var wDst, wSrc weak.Pointer[atlas.Image]
	var wSh weak.Pointer[atlas.Shader]
	func() {
		dst := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
		src := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
		sh := atlas.NewShader(etesting.ShaderProgramFill(0xff, 0, 0, 0xff), "gc-test")
		wDst = weak.Make(dst)
		wSrc = weak.Make(src)
		wSh = weak.Make(sh)

		dr := image.Rect(0, 0, 8, 8)
		dst.DrawTriangles(
			[graphics.ShaderSrcImageCount]*atlas.Image{src},
			quadVertices(8, 8, 0, 0, 1),
			graphics.QuadIndices(),
			graphicsdriver.BlendCopy, graphicsdriver.RenderState{},
			dr, [graphics.ShaderSrcImageCount]image.Rectangle{dr},
			sh, nil,
		)
		dst.DrawQuadInstances(
			[]*atlas.Image{src},
			[]graphics.QuadInstance{graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, 0, 0, 1, 1, 1, 1)},
			graphicsdriver.BlendCopy, dr, []image.Rectangle{dr}, atlas.NearestFilterShader(),
		)
	}()

	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	for range 30 {
		runtime.GC()
		if wDst.Value() == nil && wSrc.Value() == nil && wSh.Value() == nil {
			break
		}
	}
	if wDst.Value() != nil || wSrc.Value() != nil || wSh.Value() != nil {
		t.Fatalf("deferred flush pinned references: dst=%v src=%v shader=%v", wDst.Value() != nil, wSrc.Value() != nil, wSh.Value() != nil)
	}
}

func TestDeferredConcurrentDrawAndDiscardRace(t *testing.T) {
	dst := atlas.NewImage(32, 32, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer src.Deallocate()
	depthDst := atlas.NewDepthImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	defer depthDst.Deallocate()

	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		atlas.DiscardDeferred()
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame cleanup: %v", err)
		}
	}()

	dr := image.Rect(0, 0, 32, 32)
	sr := image.Rect(0, 0, 8, 8)
	shader := atlas.NearestFilterShader()

	done := make(chan struct{})
	var discardWG sync.WaitGroup
	discardWG.Add(1)
	go func() {
		defer discardWG.Done()
		for {
			select {
			case <-done:
				return
			default:
				atlas.DiscardDeferred()
				runtime.Gosched()
			}
		}
	}()

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vs := quadVertices(8, 8, 0, 0, 1)
			is := graphics.QuadIndices()
			srcs := []*atlas.Image{src, src}
			quads := []graphics.QuadInstance{
				graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, 0, 0, 1, 1, 1, 1),
				graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, 8, 0, 1, 1, 1, 1),
			}
			regs := []image.Rectangle{sr, sr}
			qVerts := make([]float32, 2*4*graphics.VertexFloatCount)
			pix := make([]byte, 4*8*8)
			for range 200 {
				dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader, nil)
				dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, regs, shader)
				dst.DrawQuads(srcs, qVerts, graphicsdriver.BlendSourceOver, dr, regs, shader)
				dst.DrawQuad(src, quads[0], graphicsdriver.BlendSourceOver, dr, sr, shader)
				depthDst.ClearDepth(1.0, image.Rect(0, 0, 16, 16))
				src.WritePixels(render.GraphicsDriver(), pix, sr)
			}
		}()
	}
	wg.Wait()
	close(done)
	discardWG.Wait()
	atlas.DiscardDeferred()
}

func TestDeferredSteadyZeroAllocs(t *testing.T) {
	dst := atlas.NewImage(64, 64, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer src.Deallocate()
	depthDst := atlas.NewDepthImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	defer depthDst.Deallocate()

	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	defer func() {
		atlas.DiscardDeferred()
		if err := render.BeginFrame(); err != nil {
			t.Errorf("BeginFrame cleanup: %v", err)
		}
	}()

	dr := image.Rect(0, 0, 64, 64)
	sr := image.Rect(0, 0, 8, 8)
	shader := atlas.NearestFilterShader()
	vs := quadVertices(8, 8, 0, 0, 1)
	is := graphics.QuadIndices()
	uniforms := []uint32{1, 2, 3, 4}
	srcs := []*atlas.Image{src, src, src, src}
	quads := make([]graphics.QuadInstance, len(srcs))
	regs := []image.Rectangle{sr, sr, sr, sr}
	qVerts := make([]float32, len(srcs)*4*graphics.VertexFloatCount)
	pix := make([]byte, 4*8*8)

	runBatch := func() {
		for range 8 {
			dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader, nil)
			dst.DrawTriangles([graphics.ShaderSrcImageCount]*atlas.Image{src}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{sr}, shader, uniforms)
			dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, regs, shader)
			dst.DrawSameSourceQuadInstances(src, quads, graphicsdriver.BlendSourceOver, dr, sr, shader)
			dst.DrawQuads(srcs, qVerts, graphicsdriver.BlendSourceOver, dr, regs, shader)
			dst.DrawQuad(src, quads[0], graphicsdriver.BlendSourceOver, dr, sr, shader)
			depthDst.ClearDepth(1.0, image.Rect(0, 0, 16, 16))
			src.WritePixels(render.GraphicsDriver(), pix, sr)
		}
		atlas.DiscardDeferred()
	}

	// Warm up slabs.
	runBatch()
	if allocs := testing.AllocsPerRun(50, runBatch); allocs != 0 {
		t.Fatalf("steady deferred draw batch allocated %v times/run, want 0", allocs)
	}
}
