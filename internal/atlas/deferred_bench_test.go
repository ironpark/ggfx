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
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/render"
	etesting "github.com/ironpark/ggfx/internal/testing"
)

func leaveFrameForBench(b *testing.B) {
	b.Helper()
	if err := render.EndFrame(); err != nil {
		b.Fatalf("EndFrame: %v", err)
	}
	b.Cleanup(func() {
		atlas.DiscardDeferred()
		if err := render.BeginFrame(); err != nil {
			b.Errorf("BeginFrame cleanup: %v", err)
		}
	})
}

func BenchmarkDrawTrianglesSteady(b *testing.B) {
	const (
		w, h      = 16, 16
		batchSize = 256
	)
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(render.GraphicsDriver(), make([]byte, 4*w*h), image.Rect(0, 0, w, h))

	srcs := [graphics.ShaderSrcImageCount]*atlas.Image{src}
	vs := quadVertices(w, h, 0, 0, 1)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, w, h)
	sr := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, w, h)}
	shader := atlas.NearestFilterShader()
	uniforms := []uint32{1, 2, 3, 4}
	uniformShader := atlas.NewShader(etesting.ShaderProgramFill(0xff, 0xff, 0xff, 0xff), "")
	defer uniformShader.Deallocate()

	leaveFrameForBench(b)

	b.Run("DeferredDiscard", func(b *testing.B) {
		for range batchSize {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, shader, nil)
		}
		atlas.DiscardDeferred()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, shader, nil)
			if i%batchSize == batchSize-1 {
				b.StopTimer()
				atlas.DiscardDeferred()
				b.StartTimer()
			}
		}
	})

	b.Run("DeferredWithUniforms", func(b *testing.B) {
		for range batchSize {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, uniformShader, uniforms)
		}
		atlas.DiscardDeferred()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, uniformShader, uniforms)
			if i%batchSize == batchSize-1 {
				b.StopTimer()
				atlas.DiscardDeferred()
				b.StartTimer()
			}
		}
	})

	b.Run("DeferredFlushCycle", func(b *testing.B) {
		for range batchSize {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, shader, nil)
		}
		if err := render.BeginFrame(); err != nil {
			b.Fatal(err)
		}
		if err := render.EndFrame(); err != nil {
			b.Fatal(err)
		}
		if err := render.Flush(false); err != nil {
			b.Fatal(err)
		}
		if err := render.DrainDisposals(); err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			dst.DrawTriangles(srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, sr, shader, nil)
			if i%batchSize == batchSize-1 {
				b.StopTimer()
				if err := render.BeginFrame(); err != nil {
					b.Fatal(err)
				}
				if err := render.EndFrame(); err != nil {
					b.Fatal(err)
				}
				if err := render.Flush(false); err != nil {
					b.Fatal(err)
				}
				if err := render.DrainDisposals(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		}
	})
}

func BenchmarkDrawQuadInstancesSteady(b *testing.B) {
	const (
		dstW, dstH = 800, 200
		quadCount  = 80
		batchSize  = 64
	)
	dst := atlas.NewImage(dstW, dstH, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(render.GraphicsDriver(), make([]byte, 4*8*8), image.Rect(0, 0, 8, 8))

	srcs := make([]*atlas.Image, quadCount)
	quads := make([]graphics.QuadInstance, quadCount)
	srcRegions := make([]image.Rectangle, quadCount)
	for k := range quadCount {
		srcs[k] = src
		quads[k] = graphics.QuadInstanceFromSrcAndScale(0, 0, 8, 8, 1, 1, float32(k*9), 0, 1, 1, 1, 1)
		srcRegions[k] = image.Rect(0, 0, 8, 8)
	}
	dr := image.Rect(0, 0, dstW, dstH)
	shader := atlas.NearestFilterShader()

	leaveFrameForBench(b)

	b.Run("DeferredDiscard", func(b *testing.B) {
		for range batchSize {
			dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
		}
		atlas.DiscardDeferred()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
			if i%batchSize == batchSize-1 {
				b.StopTimer()
				atlas.DiscardDeferred()
				b.StartTimer()
			}
		}
	})

	b.Run("DeferredFlushCycle", func(b *testing.B) {
		for range batchSize {
			dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
		}
		if err := render.BeginFrame(); err != nil {
			b.Fatal(err)
		}
		if err := render.EndFrame(); err != nil {
			b.Fatal(err)
		}
		if err := render.Flush(false); err != nil {
			b.Fatal(err)
		}
		if err := render.DrainDisposals(); err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			dst.DrawQuadInstances(srcs, quads, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
			if i%batchSize == batchSize-1 {
				b.StopTimer()
				if err := render.BeginFrame(); err != nil {
					b.Fatal(err)
				}
				if err := render.EndFrame(); err != nil {
					b.Fatal(err)
				}
				if err := render.Flush(false); err != nil {
					b.Fatal(err)
				}
				if err := render.DrainDisposals(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		}
	})
}

func BenchmarkDrawQuadsSteady(b *testing.B) {
	const (
		dstW, dstH = 800, 200
		quadCount  = 80
		batchSize  = 64
	)
	dst := atlas.NewImage(dstW, dstH, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(8, 8, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(render.GraphicsDriver(), make([]byte, 4*8*8), image.Rect(0, 0, 8, 8))

	srcs := make([]*atlas.Image, quadCount)
	vs := make([]float32, quadCount*4*graphics.VertexFloatCount)
	srcRegions := make([]image.Rectangle, quadCount)
	for k := range quadCount {
		srcs[k] = src
		graphics.QuadVerticesFromDstAndSrc(
			vs[k*4*graphics.VertexFloatCount:(k+1)*4*graphics.VertexFloatCount],
			float32(k*9), 0, float32(k*9+8), 8,
			0, 0, 8, 8,
			1, 1, 1, 1,
		)
		srcRegions[k] = image.Rect(0, 0, 8, 8)
	}
	dr := image.Rect(0, 0, dstW, dstH)
	shader := atlas.NearestFilterShader()

	leaveFrameForBench(b)

	for range batchSize {
		dst.DrawQuads(srcs, vs, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
	}
	atlas.DiscardDeferred()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		dst.DrawQuads(srcs, vs, graphicsdriver.BlendSourceOver, dr, srcRegions, shader)
		if i%batchSize == batchSize-1 {
			b.StopTimer()
			atlas.DiscardDeferred()
			b.StartTimer()
		}
	}
}

func BenchmarkDrawQuadSteady(b *testing.B) {
	const (
		w, h      = 16, 16
		batchSize = 256
	)
	dst := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer dst.Deallocate()
	src := atlas.NewImage(w, h, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(render.GraphicsDriver(), make([]byte, 4*w*h), image.Rect(0, 0, w, h))

	q := graphics.QuadInstanceFromSrcAndScale(0, 0, w, h, 1, 1, 0, 0, 1, 1, 1, 1)
	dr := image.Rect(0, 0, w, h)
	sr := image.Rect(0, 0, w, h)
	shader := atlas.NearestFilterShader()

	leaveFrameForBench(b)

	for range batchSize {
		dst.DrawQuad(src, q, graphicsdriver.BlendSourceOver, dr, sr, shader)
	}
	atlas.DiscardDeferred()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		dst.DrawQuad(src, q, graphicsdriver.BlendSourceOver, dr, sr, shader)
		if i%batchSize == batchSize-1 {
			b.StopTimer()
			atlas.DiscardDeferred()
			b.StartTimer()
		}
	}
}
