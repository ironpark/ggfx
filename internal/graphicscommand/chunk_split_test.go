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

package graphicscommand

import (
	"errors"
	"image"
	"math"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/debug"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// chunkCaptureDriver records every SetVertices, SetQuadInstances, DrawTriangles, and DrawQuads
// call so tests can verify exact vertex/index correspondence across multi-chunk flushes.
type chunkCaptureDriver struct {
	graphicsdriver.Graphics
	instanced bool

	// Active uploaded buffers for the current chunk.
	curVS []float32
	curES []uint32
	curQS []graphics.QuadInstance

	verticesLost bool
	quadsLost    bool

	// History of uploads and draws.
	vertexUploads []chunkVertexUpload
	quadUploads   [][]graphics.QuadInstance
	triDraws      []capturedTriDraw
	quadDraws     []capturedQuadDraw

	// Optional hook to inject a mid-chunk rollback on a specific draw/write.
	onWritePixels func(img *chunkCaptureImage) error
}

type chunkVertexUpload struct {
	vs []float32
	es []uint32
}

type capturedTriDraw struct {
	dstID       int
	indexOffset int
	indexCount  int
	// resolvedX records the DstX0 (vertex[0]) of every vertex referenced by this draw's indices,
	// proving that indices point to the exact intended vertices in curVS.
	resolvedX []float32
}

type capturedQuadDraw struct {
	dstID      int
	quadOffset int
	quadCount  int
	resolvedX  []float32
}

type chunkCaptureImage struct {
	graphicsdriver.Image
	id  int
	drv *chunkCaptureDriver
}

func (img *chunkCaptureImage) WritePixels([]graphicsdriver.PixelsArgs) error {
	if img.drv != nil && img.drv.onWritePixels != nil {
		return img.drv.onWritePixels(img)
	}
	return nil
}

func (img *chunkCaptureImage) Dispose() {}

func (img *chunkCaptureImage) CreateFailed() bool { return false }

var _ graphicsdriver.UncommittedImage = (*chunkCaptureImage)(nil)

type chunkCaptureShader struct {
	graphicsdriver.Shader
}

func (d *chunkCaptureDriver) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            4096,
		ClipSpaceDepthZeroToOne: true,
		SupportsInstancedQuads:  d.instanced,
	}
}

func (d *chunkCaptureDriver) FlipsY() bool                  { return false }
func (d *chunkCaptureDriver) ClipSpaceDepthZeroToOne() bool { return true }
func (d *chunkCaptureDriver) Begin() error                  { return nil }
func (d *chunkCaptureDriver) End(graphicsdriver.FlushMode) error {
	return nil
}

func (d *chunkCaptureDriver) SetVertices(vertices []float32, indices []uint32) error {
	d.curVS = slices.Clone(vertices)
	d.curES = slices.Clone(indices)
	d.verticesLost = false
	d.vertexUploads = append(d.vertexUploads, chunkVertexUpload{
		vs: d.curVS,
		es: d.curES,
	})
	return nil
}

func (d *chunkCaptureDriver) SetQuadInstances(quads []graphics.QuadInstance) error {
	d.curQS = slices.Clone(quads)
	d.quadsLost = false
	d.quadUploads = append(d.quadUploads, d.curQS)
	return nil
}

func (d *chunkCaptureDriver) DrawTriangles(dst graphicsdriver.Image, _ [graphics.ShaderSrcImageCount]graphicsdriver.Image, _ graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, _ graphicsdriver.Blend, _ graphicsdriver.RenderState, _ []uint32, _ graphicsdriver.UniformVersions) error {
	if d.verticesLost {
		return errVerticesLost
	}
	var count int
	for _, r := range dstRegions {
		count += r.IndexCount
	}
	nVerts := len(d.curVS) / graphics.VertexFloatCount
	resolved := make([]float32, count)
	for k := range count {
		idx := d.curES[indexOffset+k]
		if int(idx) >= nVerts {
			return errors.New("chunkCaptureDriver: vertex index out of bounds")
		}
		resolved[k] = d.curVS[int(idx)*graphics.VertexFloatCount]
	}
	d.triDraws = append(d.triDraws, capturedTriDraw{
		dstID:       dst.(*chunkCaptureImage).id,
		indexOffset: indexOffset,
		indexCount:  count,
		resolvedX:   resolved,
	})
	return nil
}

func (d *chunkCaptureDriver) DrawQuads(dst graphicsdriver.Image, _ [graphics.ShaderSrcImageCount]graphicsdriver.Image, _ graphicsdriver.Shader, dstRegions []graphicsdriver.QuadDstRegion, quadOffset int, _ graphicsdriver.Blend, _ []uint32, _ graphicsdriver.UniformVersions) error {
	if d.quadsLost {
		return errQuadsLost
	}
	var count int
	for _, r := range dstRegions {
		count += r.QuadCount
	}
	resolved := make([]float32, count)
	for k := range count {
		resolved[k] = d.curQS[quadOffset+k].DstX0
	}
	d.quadDraws = append(d.quadDraws, capturedQuadDraw{
		dstID:      dst.(*chunkCaptureImage).id,
		quadOffset: quadOffset,
		quadCount:  count,
		resolvedX:  resolved,
	})
	return nil
}

var _ graphicsdriver.InstancedQuadDrawer = (*chunkCaptureDriver)(nil)

func withChunkLimits(t *testing.T, maxVerts, maxQuads int) {
	t.Helper()
	oldV := maxVertexFloatCountLimit
	oldQ := maxQuadCountLimit
	maxVertexFloatCountLimit = maxVerts * graphics.VertexFloatCount
	maxQuadCountLimit = maxQuads
	t.Cleanup(func() {
		maxVertexFloatCountLimit = oldV
		maxQuadCountLimit = oldQ
	})
}

func makeTaggedVertices(nVerts int, tag float32) ([]float32, []uint32) {
	vs := make([]float32, nVerts*graphics.VertexFloatCount)
	is := make([]uint32, nVerts)
	for i := range nVerts {
		vs[i*graphics.VertexFloatCount] = tag + float32(i)
		is[i] = uint32(i)
	}
	return vs, is
}

func makeTaggedQuads(nQuads int, tag float32) []graphics.QuadInstance {
	qs := make([]graphics.QuadInstance, nQuads)
	for i := range nQuads {
		x := tag + float32(i)
		qs[i] = graphics.QuadInstance{DstX0: x, DstX1: x + 0.5}
	}
	return qs
}

func newCaptureImage(drv *chunkCaptureDriver, id int) *Image {
	return &Image{
		image:  &chunkCaptureImage{id: id, drv: drv},
		state:  proxyLive,
		width:  16,
		height: 16,
		id:     id,
	}
}

func newCaptureShader() *Shader {
	return &Shader{
		shader: chunkCaptureShader{},
		state:  proxyLive,
		ir:     faultHarnessShaderIR(),
	}
}

// TestQuadTriggeredChunkSplitRebasesTriangleIndices verifies B3 across both instanced and
// fallback paths, including combined quad-induced splits and enqueue-time triangle splits.
func TestQuadTriggeredChunkSplitRebasesTriangleIndices(t *testing.T) {
	t.Run("instanced quad split rebases subsequent triangles", func(t *testing.T) {
		withChunkLimits(t, 20, 4)

		var q commandQueue
		drv := &chunkCaptureDriver{instanced: true}
		dst := newCaptureImage(drv, 1)
		sh := newCaptureShader()
		dr := image.Rect(0, 0, 16, 16)

		v0, i0 := makeTaggedVertices(4, 100)
		v1, i1 := makeTaggedVertices(4, 200)
		v2, i2 := makeTaggedVertices(4, 300)

		// T0 (4 verts, enq base 0) -> Q0 (3 quads) -> Q1 (3 quads, splits!) -> T1 (enq base 4) -> T2 (enq base 8).
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v0, i0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(3, 10), graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(3, 20), graphicsdriver.BlendCopy, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v1, i1, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v2, i2, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

		if err := q.flush(drv, graphicsdriver.FlushModeEndFrame, debug.SwitchFrameLogger()); err != nil {
			t.Fatalf("flush failed: %v", err)
		}

		if got := len(drv.vertexUploads); got != 2 {
			t.Fatalf("SetVertices uploads = %d, want 2", got)
		}
		if got, want := drv.vertexUploads[0].es, []uint32{0, 1, 2, 3}; !slices.Equal(got, want) {
			t.Errorf("chunk 1 indices = %v, want %v", got, want)
		}
		if got, want := drv.vertexUploads[1].es, []uint32{0, 1, 2, 3, 4, 5, 6, 7}; !slices.Equal(got, want) {
			t.Errorf("chunk 2 rebased indices = %v, want %v", got, want)
		}
		if len(drv.triDraws) != 3 {
			t.Fatalf("triangle draws = %d, want 3", len(drv.triDraws))
		}
		wantTriX := [][]float32{
			{100, 101, 102, 103},
			{200, 201, 202, 203},
			{300, 301, 302, 303},
		}
		for idx, want := range wantTriX {
			if !slices.Equal(drv.triDraws[idx].resolvedX, want) {
				t.Errorf("tri draw %d resolved vertices = %v, want %v", idx, drv.triDraws[idx].resolvedX, want)
			}
		}
		if len(drv.quadDraws) != 2 {
			t.Fatalf("quad draws = %d, want 2", len(drv.quadDraws))
		}
		if !slices.Equal(drv.quadDraws[0].resolvedX, []float32{10, 11, 12}) || !slices.Equal(drv.quadDraws[1].resolvedX, []float32{20, 21, 22}) {
			t.Errorf("quad draws = %+v", drv.quadDraws)
		}
	})

	t.Run("fallback quad split rebases subsequent triangles", func(t *testing.T) {
		// 12 vertices max (= 3 quads max): T0 (4 verts) + Q0 (1 quad = 4 verts) = 8 <= 12;
		// Q1 (2 quads = 8 verts) forces fallback split (8 + 8 = 16 > 12).
		withChunkLimits(t, 12, 3)

		var q commandQueue
		drv := &chunkCaptureDriver{instanced: false}
		dst := newCaptureImage(drv, 1)
		sh := newCaptureShader()
		dr := image.Rect(0, 0, 16, 16)

		v0, i0 := makeTaggedVertices(4, 100)
		v1, i1 := makeTaggedVertices(4, 200)

		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v0, i0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(1, 10), graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(2, 20), graphicsdriver.BlendCopy, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v1, i1, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

		if err := q.flush(drv, graphicsdriver.FlushModeEndFrame, debug.SwitchFrameLogger()); err != nil {
			t.Fatalf("flush failed: %v", err)
		}

		if got := len(drv.vertexUploads); got != 2 {
			t.Fatalf("SetVertices uploads = %d, want 2", got)
		}
		// Chunk 2 has T1's 4 vertices at [0..3] and Q1's 2 expanded quads (8 vertices) at [4..11].
		wantChunk2ES := []uint32{0, 1, 2, 3, 4, 5, 6, 5, 6, 7, 8, 9, 10, 9, 10, 11}
		if got := drv.vertexUploads[1].es; !slices.Equal(got, wantChunk2ES) {
			t.Errorf("chunk 2 fallback indices = %v, want %v", got, wantChunk2ES)
		}
		if len(drv.triDraws) != 4 {
			t.Fatalf("fallback draws = %d, want 4", len(drv.triDraws))
		}
		// Draw 0: T0; Draw 1: Q0 (fallback); Draw 2: Q1 (fallback); Draw 3: T1 (rebased!).
		if !slices.Equal(drv.triDraws[0].resolvedX, []float32{100, 101, 102, 103}) {
			t.Errorf("T0 resolved = %v", drv.triDraws[0].resolvedX)
		}
		if !slices.Equal(drv.triDraws[3].resolvedX, []float32{200, 201, 202, 203}) {
			t.Errorf("T1 resolved = %v, want [200 201 202 203]", drv.triDraws[3].resolvedX)
		}
		// Q1 quad 0 expands to [20, 20.5, 20, 20.5] -> indices [4,5,6,5,6,7] -> [20, 20.5, 20, 20.5, 20, 20.5].
		wantQ1X := []float32{20, 20.5, 20, 20.5, 20, 20.5, 21, 21.5, 21, 21.5, 21, 21.5}
		if !slices.Equal(drv.triDraws[2].resolvedX, wantQ1X) {
			t.Errorf("Q1 fallback resolved = %v, want %v", drv.triDraws[2].resolvedX, wantQ1X)
		}
	})

	t.Run("combined quad split and enqueue-time triangle split", func(t *testing.T) {
		// maxVerts=10, maxQuads=2:
		// T0 (3 verts, enq base 0) -> Q0 (2 quads) -> Q1 (2 quads, quad split!) ->
		// T1 (3 verts, enq base 3) -> T2 (5 verts, enqueue-time split 3+3+5=11>10, enq base 0!) ->
		// T3 (3 verts, enq base 5).
		// Chunk 2 holds Q1+T1 (cannot also absorb T2 despite 3+5=8<=10 because T2 reset its base to 0).
		withChunkLimits(t, 10, 2)

		var q commandQueue
		drv := &chunkCaptureDriver{instanced: true}
		dst := newCaptureImage(drv, 1)
		sh := newCaptureShader()
		dr := image.Rect(0, 0, 16, 16)

		v0, i0 := makeTaggedVertices(3, 10)
		v1, i1 := makeTaggedVertices(3, 20)
		v2, i2 := makeTaggedVertices(5, 30)
		v3, i3 := makeTaggedVertices(3, 40)

		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v0, i0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(2, 1), graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(2, 5), graphicsdriver.BlendCopy, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v1, i1, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v2, i2, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v3, i3, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

		if err := q.flush(drv, graphicsdriver.FlushModeEndFrame, debug.SwitchFrameLogger()); err != nil {
			t.Fatalf("flush failed: %v", err)
		}

		if got := len(drv.vertexUploads); got != 3 {
			t.Fatalf("SetVertices uploads = %d, want 3", got)
		}
		if got, want := drv.vertexUploads[0].es, []uint32{0, 1, 2}; !slices.Equal(got, want) {
			t.Errorf("chunk 1 indices = %v, want %v", got, want)
		}
		if got, want := drv.vertexUploads[1].es, []uint32{0, 1, 2}; !slices.Equal(got, want) {
			t.Errorf("chunk 2 indices = %v, want %v", got, want)
		}
		if got, want := drv.vertexUploads[2].es, []uint32{0, 1, 2, 3, 4, 5, 6, 7}; !slices.Equal(got, want) {
			t.Errorf("chunk 3 indices = %v, want %v", got, want)
		}
		wantTriX := [][]float32{
			{10, 11, 12},
			{20, 21, 22},
			{30, 31, 32, 33, 34},
			{40, 41, 42},
		}
		if len(drv.triDraws) != len(wantTriX) {
			t.Fatalf("triDraws = %d, want %d", len(drv.triDraws), len(wantTriX))
		}
		for idx, want := range wantTriX {
			if !slices.Equal(drv.triDraws[idx].resolvedX, want) {
				t.Errorf("tri draw %d resolved = %v, want %v", idx, drv.triDraws[idx].resolvedX, want)
			}
		}
	})

	t.Run("quad split followed directly by enqueue-time triangle split", func(t *testing.T) {
		// maxVerts=10, maxQuads=2:
		// T0 (6 verts, enq base 0) -> Q0 (1 quad, totalV=10) -> Q1 (1 quad, fallback split!) ->
		// T1 (6 verts, enqueue-time split 6+6=12>10, enq base 0).
		// Chunk 2 takes Q1 (4 verts) + T1 (6 verts) = 10 verts, with T1 base already 0 (no rebase).
		withChunkLimits(t, 10, 2)

		var q commandQueue
		drv := &chunkCaptureDriver{instanced: false}
		dst := newCaptureImage(drv, 1)
		sh := newCaptureShader()
		dr := image.Rect(0, 0, 16, 16)

		v0, i0 := makeTaggedVertices(6, 100)
		v1, i1 := makeTaggedVertices(6, 200)

		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v0, i0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(1, 10), graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(1, 20), graphicsdriver.BlendCopy, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v1, i1, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

		if err := q.flush(drv, graphicsdriver.FlushModeEndFrame, debug.SwitchFrameLogger()); err != nil {
			t.Fatalf("flush failed: %v", err)
		}

		if got := len(drv.vertexUploads); got != 2 {
			t.Fatalf("SetVertices uploads = %d, want 2", got)
		}
		wantChunk2ES := []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 7, 8, 9}
		if got := drv.vertexUploads[1].es; !slices.Equal(got, wantChunk2ES) {
			t.Errorf("chunk 2 fallback indices = %v, want %v", got, wantChunk2ES)
		}
		if !slices.Equal(drv.triDraws[3].resolvedX, []float32{200, 201, 202, 203, 204, 205}) {
			t.Errorf("T1 resolved = %v", drv.triDraws[3].resolvedX)
		}
	})

	t.Run("rebased chunk re-uploaded on mid-chunk rollback is not double-rebased", func(t *testing.T) {
		withChunkLimits(t, 20, 2)

		var q commandQueue
		drv := &chunkCaptureDriver{instanced: true}
		dst := newCaptureImage(drv, 1)
		trigger := newCaptureImage(drv, 2)
		sh := newCaptureShader()
		dr := image.Rect(0, 0, 16, 16)

		drv.onWritePixels = func(img *chunkCaptureImage) error {
			if img.id == 2 {
				drv.verticesLost = true
				drv.quadsLost = true
				return batchRolledBackError{}
			}
			return nil
		}

		v0, i0 := makeTaggedVertices(4, 100)
		v1, i1 := makeTaggedVertices(4, 200)
		v2, i2 := makeTaggedVertices(4, 300)

		// Chunk 1: T0 (4 verts) + Q0 (2 quads)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v0, i0, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(2, 10), graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		// Chunk 2: Q1 (2 quads, splits!) + T1 (rebased 4..7 -> 0..3) + trigger (rolls back!) + T2 (rebased 8..11 -> 4..7)
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, makeTaggedQuads(2, 20), graphicsdriver.BlendCopy, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v1, i1, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		q.Enqueue(&writePixelsCommand{
			dst: trigger,
			args: []writePixelsCommandArgs{{
				pixels: makeFilledManagedBytes(4, 1),
				region: image.Rect(0, 0, 1, 1),
			}},
		})
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*Image{}, v2, i2, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

		err := q.flush(drv, graphicsdriver.FlushModeEndFrame, debug.SwitchFrameLogger())
		if !errors.Is(err, batchRolledBackError{}) {
			t.Fatalf("flush err = %v, want %v", err, batchRolledBackError{})
		}
		// Upload 0: chunk 1; Upload 1: chunk 2 initial; Upload 2: chunk 2 re-upload after rollback.
		if got := len(drv.vertexUploads); got != 3 {
			t.Fatalf("SetVertices uploads = %d, want 3", got)
		}
		wantChunk2ES := []uint32{0, 1, 2, 3, 4, 5, 6, 7}
		if !slices.Equal(drv.vertexUploads[1].es, wantChunk2ES) || !slices.Equal(drv.vertexUploads[2].es, wantChunk2ES) {
			t.Errorf("chunk 2 indices initial=%v reupload=%v, want both %v", drv.vertexUploads[1].es, drv.vertexUploads[2].es, wantChunk2ES)
		}
		if len(drv.triDraws) != 3 {
			t.Fatalf("triDraws = %d, want 3", len(drv.triDraws))
		}
		if !slices.Equal(drv.triDraws[2].resolvedX, []float32{300, 301, 302, 303}) {
			t.Errorf("T2 after re-upload resolved = %v, want [300 301 302 303]", drv.triDraws[2].resolvedX)
		}
	})
}

func TestMaxQuadCount32BitSafe(t *testing.T) {
	if int64(maxQuadCount)*4*graphics.VertexFloatCount > int64(maxVertexFloatCount) {
		t.Errorf("maxQuadCount (%d) * 4 * VertexFloatCount exceeds maxVertexFloatCount (%d)", maxQuadCount, maxVertexFloatCount)
	}
	if uint64(maxQuadCount)*graphics.QuadInstanceBytes > math.MaxUint32 {
		t.Errorf("maxQuadCount (%d) * QuadInstanceBytes exceeds MaxUint32", maxQuadCount)
	}
	// Verify the exact 32-bit formula cannot overflow int32.
	const maxVertexFloat32 = (math.MaxInt32 / graphics.VertexFloatCount) * graphics.VertexFloatCount
	const maxQuad32 = min(math.MaxUint32/graphics.QuadInstanceBytes, maxVertexFloat32/(4*graphics.VertexFloatCount))
	if int64(maxQuad32)*4*graphics.VertexFloatCount > math.MaxInt32 {
		t.Errorf("32-bit maxQuadCount (%d) overflows int32 fallback totalV", maxQuad32)
	}
	if int64(maxQuad32)*6 > math.MaxInt32 {
		t.Errorf("32-bit maxQuadCount (%d) overflows int32 fallback totalE", maxQuad32)
	}
}
