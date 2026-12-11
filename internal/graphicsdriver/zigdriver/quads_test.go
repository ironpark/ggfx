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
	"image"
	"math"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

func makeQuadTestUniforms(dstW, dstH, srcW, srcH int, flipsY bool) []uint32 {
	u := make([]uint32, InternalUniformDwords)
	u[graphics.DstTextureSizeUniformDwordIndex] = math.Float32bits(float32(dstW))
	u[graphics.DstTextureSizeUniformDwordIndex+1] = math.Float32bits(float32(dstH))
	u[graphics.SourceTextureSizeUniformDwordIndex] = math.Float32bits(float32(srcW))
	u[graphics.SourceTextureSizeUniformDwordIndex+1] = math.Float32bits(float32(srcH))
	p := u[graphics.ProjectionMatrixUniformDwordIndex:]
	p[0] = math.Float32bits(2 / float32(dstW))
	if flipsY {
		p[5] = math.Float32bits(-2 / float32(dstH))
		p[13] = math.Float32bits(1)
	} else {
		p[5] = math.Float32bits(2 / float32(dstH))
		p[13] = math.Float32bits(-1)
	}
	p[10] = math.Float32bits(1)
	p[12] = math.Float32bits(-1)
	p[15] = math.Float32bits(1)
	return u
}

func TestInstancedQuadsHostInlineAndSharedPaths(t *testing.T) {
	g := newTestGraphics(t, Options{Slots: 2})
	defer func() {
		if err := g.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if !g.Capabilities().SupportsInstancedQuads {
		t.Skip("backend does not advertise SupportsInstancedQuads")
	}

	prog, err := shader.Compile(builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe), 1)
	if err != nil {
		t.Fatalf("shader.Compile: %v", err)
	}
	sh, err := g.NewShader(prog.Descriptor())
	if err != nil {
		t.Fatalf("NewShader: %v", err)
	}
	defer sh.Dispose()

	src, err := g.NewImage(16, 16, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage src: %v", err)
	}
	defer src.Dispose()

	dst, err := g.NewImage(64, 64, graphicsdriver.PixelFormatRGBA8)
	if err != nil {
		t.Fatalf("NewImage dst: %v", err)
	}
	defer dst.Dispose()

	srcPix := make([]byte, 16*16*4)
	for i := 0; i < len(srcPix); i += 4 {
		srcPix[i+0] = 0x20
		srcPix[i+1] = 0x80
		srcPix[i+2] = 0xe0
		srcPix[i+3] = 0xff
	}

	uniforms := makeQuadTestUniforms(64, 64, 16, 16, g.FlipsY())
	var srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image
	srcs[0] = src

	checkPixel := func(t *testing.T, x, y int, r, gr, b, a byte) {
		t.Helper()
		if g.Caps().Backend == BackendNull {
			return
		}
		got := make([]byte, 4)
		if err := dst.ReadPixels([]graphicsdriver.PixelsArgs{{Pixels: got, Region: image.Rect(x, y, x+1, y+1)}}); err != nil {
			t.Fatalf("ReadPixels(%d,%d): %v", x, y, err)
		}
		if got[0] != r || got[1] != gr || got[2] != b || got[3] != a {
			t.Fatalf("pixel(%d,%d) = %v, want [%d %d %d %d]", x, y, got, r, gr, b, a)
		}
	}

	// 1. Shared upload arena path (default when shared arena is active).
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := src.WritePixels([]graphicsdriver.PixelsArgs{{Pixels: srcPix, Region: image.Rect(0, 0, 16, 16)}}); err != nil {
		t.Fatalf("WritePixels: %v", err)
	}
	quads := []graphics.QuadInstance{
		{DstX0: 2, DstY0: 2, DstX1: 10, DstY1: 10, SrcX0: 0, SrcY0: 0, SrcX1: 16, SrcY1: 16, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX0: 20, DstY0: 20, DstX1: 28, DstY1: 28, SrcX0: 0, SrcY0: 0, SrcX1: 16, SrcY1: 16, ColorR: 0.5, ColorG: 1, ColorB: 0.5, ColorA: 1},
	}
	if err := g.SetQuadInstances(quads); err != nil {
		t.Fatalf("SetQuadInstances(shared): %v", err)
	}
	ver := graphicsdriver.UniformVersions{Internal: graphicsdriver.NewUniformVersion()}
	regions := []graphicsdriver.QuadDstRegion{
		{Region: image.Rect(0, 0, 64, 64), QuadCount: 1},
		{Region: image.Rect(16, 16, 64, 64), QuadCount: 1},
	}
	if err := g.DrawQuads(dst, srcs, sh, regions, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(shared): %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(shared): %v", err)
	}
	checkPixel(t, 5, 5, 0x20, 0x80, 0xe0, 0xff)
	checkPixel(t, 24, 24, 0x10, 0x80, 0x70, 0xff)

	// 2. Host-pointer inline bufferless path (<= 85 quads with forceHeap=true -> Metal setVertexBytes).
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin(inline): %v", err)
	}
	g.ring.cur().forceHeap = true
	inlineQuads := []graphics.QuadInstance{
		{DstX0: 32, DstY0: 2, DstX1: 40, DstY1: 10, SrcX0: 0, SrcY0: 0, SrcX1: 16, SrcY1: 16, ColorR: 1, ColorG: 0.5, ColorB: 0.5, ColorA: 1},
	}
	if err := g.SetQuadInstances(inlineQuads); err != nil {
		t.Fatalf("SetQuadInstances(inline): %v", err)
	}
	if err := g.DrawQuads(dst, srcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 64, 64), QuadCount: 1}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(inline): %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(inline): %v", err)
	}
	checkPixel(t, 36, 6, 0x20, 0x40, 0x70, 0xff)

	// 3. Host-pointer buffered path (> 85 quads -> 100 quads in upload buffer).
	if err := g.Begin(); err != nil {
		t.Fatalf("Begin(large): %v", err)
	}
	g.ring.cur().forceHeap = true
	largeQuads := make([]graphics.QuadInstance, 100)
	for i := range largeQuads {
		largeQuads[i] = graphics.QuadInstance{
			DstX0: 44, DstY0: 44, DstX1: 52, DstY1: 52,
			SrcX0: 0, SrcY0: 0, SrcX1: 16, SrcY1: 16,
			ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1,
		}
	}
	if err := g.SetQuadInstances(largeQuads); err != nil {
		t.Fatalf("SetQuadInstances(large): %v", err)
	}
	if err := g.DrawQuads(dst, srcs, sh, []graphicsdriver.QuadDstRegion{{Region: image.Rect(0, 0, 64, 64), QuadCount: 100}}, 0, graphicsdriver.BlendCopy, uniforms, ver); err != nil {
		t.Fatalf("DrawQuads(large): %v", err)
	}
	if err := g.End(graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatalf("End(large): %v", err)
	}
	checkPixel(t, 48, 48, 0x20, 0x80, 0xe0, 0xff)
}
