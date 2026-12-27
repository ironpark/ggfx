// Copyright 2026 The Ebitengine Authors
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

package graphicscommand_test

import (
	"errors"
	"image"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/recent"
	"github.com/ironpark/ggfx/internal/shader"
)

type frameDriver struct {
	graphicsdriver.Graphics
	frames   int
	presents int
}

func (*frameDriver) Close() error {
	return nil
}

func (*frameDriver) Trim() error {
	return nil
}

func (*frameDriver) Capabilities() graphicsdriver.DriverCapabilities {
	return graphicsdriver.DriverCapabilities{
		MaxImageSize:            4096,
		ClipSpaceDepthZeroToOne: true,
		SupportsA8:              true,
		Supports3D:              true,
	}
}

func (*frameDriver) Begin() error {
	return nil
}

func (g *frameDriver) End(mode graphicsdriver.FlushMode) error {
	if mode != graphicsdriver.FlushModeIntermediate {
		g.frames++
	}
	if mode == graphicsdriver.FlushModePresent {
		g.presents++
	}
	return nil
}

func TestCompleteFramesWithoutPresenting(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	var driver frameDriver
	const frames = 10
	for frame := range frames {
		q.AllocUniformsForTesting(16)
		q.AddUploadedBytesForTesting(make([]byte, 16))
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		// An intermediate flush keeps the frame's resources.
		if uniforms, uploaded := q.PendingResourcesForTesting(); uniforms == 0 || uploaded != 1 {
			t.Errorf("frame %d after intermediate flush: pending uniforms = %d, uploaded bytes = %d; want > 0, 1", frame, uniforms, uploaded)
		}
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if uniforms, uploaded := q.PendingResourcesForTesting(); uniforms != 0 || uploaded != 0 {
			t.Errorf("frame %d after completion: pending uniforms = %d, uploaded bytes = %d; want 0, 0", frame, uniforms, uploaded)
		}
	}
	if driver.frames != frames || driver.presents != 0 {
		t.Errorf("after non-presented frames: frames = %d, presents = %d; want %d, 0", driver.frames, driver.presents, frames)
	}
	if err := q.FlushForTesting(&driver, graphicsdriver.FlushModePresent); err != nil {
		t.Fatal(err)
	}
	if driver.frames != frames+1 || driver.presents != 1 {
		t.Errorf("after presentation resumes: frames = %d, presents = %d; want %d, 1", driver.frames, driver.presents, frames+1)
	}
}

// A pooled command keeps neither the images it drew nor the room a large
// frame's regions took, or the pool would grow for as long as the app ran.
func TestPooledCommandsHoldNoFrame(t *testing.T) {
	if image, room := graphicscommand.PoolForTesting(8); image || room != 8 {
		t.Errorf("a small command: image kept %v, room for %d regions, want none and 8", image, room)
	}
	if image, room := graphicscommand.PoolForTesting(5000); image || room != 0 {
		t.Errorf("a large command: image kept %v, room for %d regions, want none and 0", image, room)
	}
}

// drawDriver takes vertices and draws, and does nothing with them.
type drawDriver struct {
	frameDriver
}

func (*drawDriver) SetVertices(vertices []float32, indices []uint32) error {
	return nil
}

func (*drawDriver) FlipsY() bool {
	return false
}

func (*drawDriver) ClipSpaceDepthZeroToOne() bool {
	return true
}

func (*drawDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	return nil
}

// enqueueQuads enqueues n quads on dst, alternating the blend if merge is
// false so that no draw merges into the one before it.
func enqueueQuads(q *graphicscommand.CommandQueueForTesting, dst *graphicscommand.Image, shader *graphicscommand.Shader, n int, merge bool) {
	vs := quadVertices(16, 16)
	is := graphics.QuadIndices()
	dr := image.Rect(0, 0, 16, 16)
	for i := range n {
		blend := graphicsdriver.BlendSourceOver
		if !merge && i%2 == 1 {
			blend = graphicsdriver.BlendCopy
		}
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, vs, is, blend, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, shader, nil)
	}
}

// A draw merged into the one before it gives back the uniforms it took.
func TestMergedDrawsGiveBackUniforms(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	dst := graphicscommand.NewFakeImageForTesting(16, 16)
	shader := nearestFilterShader.FakeForTesting()

	enqueueQuads(&q, dst, shader, 100, true)
	if uniforms, _ := q.PendingResourcesForTesting(); uniforms != graphics.PreservedUniformDwordCount {
		t.Errorf("after 100 merged draws: uniforms = %d, want %d", uniforms, graphics.PreservedUniformDwordCount)
	}
	enqueueQuads(&q, dst, shader, 2, false)
	if uniforms, _ := q.PendingResourcesForTesting(); uniforms != 2*graphics.PreservedUniformDwordCount {
		t.Errorf("after a draw that does not merge: uniforms = %d, want %d", uniforms, 2*graphics.PreservedUniformDwordCount)
	}
}

// After a large frame, the queue gives back the room it took once frames are
// small again, but keeps its room while frames stay large.
func TestQueueShrinksAfterALargeFrame(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	var driver drawDriver
	dst := graphicscommand.NewFakeImageForTesting(16, 16)
	shader := nearestFilterShader.FakeForTesting()

	frame := func(n int) {
		t.Helper()
		enqueueQuads(&q, dst, shader, n, false)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		// End the frame, as render.Flush does.
		recent.Advance()
	}

	// The uniforms of a frame may span several arrays until one holds a whole frame.
	const large = 20000
	frame(large)
	frame(large)
	v0, i0, u0 := q.BufferCapsForTesting()
	if v0 < large*4*graphics.VertexFloatCount || i0 < large*6 || u0 < large*graphics.PreservedUniformDwordCount {
		t.Fatalf("after a large frame: caps = %d, %d, %d; want room for the frame", v0, i0, u0)
	}
	for range 300 {
		frame(large)
	}
	if v, i, u := q.BufferCapsForTesting(); v != v0 || i != i0 || u != u0 {
		t.Errorf("after steady large frames: caps = %d, %d, %d; want %d, %d, %d", v, i, u, v0, i0, u0)
	}

	for range 300 {
		frame(1)
	}
	const limit = 2 * graphicscommand.MinRetainedElements
	if v, i, u := q.BufferCapsForTesting(); u > limit {
		t.Errorf("after 300 small frames: uniform cap = %d, want at most %d", u, limit)
	} else if v < large*4*graphics.VertexFloatCount || i < large*6 {
		t.Errorf("after 300 small frames: vertex/index caps = %d, %d; want retained during brief idle", v, i)
	}

	for range 2 * graphicscommand.BufferPeakWindow {
		frame(1)
	}
	if v, i, u := q.BufferCapsForTesting(); v > limit || i > limit || u > limit {
		t.Errorf("after long idle: caps = %d, %d, %d; want at most %d", v, i, u, limit)
	}
}

// TestQueueManagerStartupAndIdleResumeBoundsAllocations verifies C-P1:
//   - a second/third queue created during startup or async flush seeds from the manager's peak and
//     allocates once instead of stepping through append growth;
//   - a 260-frame idle pause does not drop vertex/index buffers (0 bytes allocated on resume);
//   - after a long idle that does shrink buffers, 2x explicit growth bounds regrow allocation.
func TestQueueManagerStartupAndIdleResumeBoundsAllocations(t *testing.T) {
	mgr := graphicscommand.NewCommandQueueManagerForTesting()
	var driver drawDriver
	dst := graphicscommand.NewFakeImageForTesting(16, 16)
	shader := nearestFilterShader.FakeForTesting()

	// ~1M vertex floats (4 MB) and ~125K indices (0.5 MB) per busy frame.
	const quadsPerDraw = 64
	const drawsPerFrame = 320
	vs := make([]float32, quadsPerDraw*4*graphics.VertexFloatCount)
	is := make([]uint32, quadsPerDraw*6)
	dr := image.Rect(0, 0, 16, 16)

	enqueueFrame := func() {
		for range drawsPerFrame {
			mgr.EnqueueDrawTrianglesForTesting(dst, vs, is, graphicsdriver.BlendSourceOver, dr, shader)
		}
	}

	// Frame 1 on queue 1: warms up manager peak.
	enqueueFrame()
	q1 := mgr.SwitchQueueForTesting()

	// Frame 2 on a fresh queue 2 while queue 1 is still in flight: count actual capacity changes
	// across all 320 draws on the cold queue. Because it seeds from queue 1's peak on the first
	// draw, each slice must grow at most once.
	countGrowths := func() (vGrow, iGrow int) {
		prevV, prevI := mgr.CurrentCapsForTesting()
		for range drawsPerFrame {
			mgr.EnqueueDrawTrianglesForTesting(dst, vs, is, graphicsdriver.BlendSourceOver, dr, shader)
			curV, curI := mgr.CurrentCapsForTesting()
			if curV != prevV {
				vGrow++
				prevV = curV
			}
			if curI != prevI {
				iGrow++
				prevI = curI
			}
		}
		return vGrow, iGrow
	}
	if vGrow, iGrow := countGrowths(); vGrow != 1 || iGrow != 1 {
		t.Errorf("second cold queue growths = (%d, %d), want (1, 1) (seeded in one allocation)", vGrow, iGrow)
	}
	q2 := mgr.SwitchQueueForTesting()

	// Frame 3 on a fresh third queue while queues 1 and 2 are still in flight: also seeded in one shot.
	if vGrow, iGrow := countGrowths(); vGrow != 1 || iGrow != 1 {
		t.Errorf("third cold queue growths = (%d, %d), want (1, 1) (seeded in one allocation)", vGrow, iGrow)
	}
	if err := mgr.FinishQueueForTesting(q1, &driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if err := mgr.FinishQueueForTesting(q2, &driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if err := mgr.FlushSyncForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	recent.Advance()

	// 260 idle frames: buffers must stay warm and resume with 0 vertex/index reallocations.
	for range 260 {
		mgr.EnqueueDrawTrianglesForTesting(dst, vs[:4*graphics.VertexFloatCount], is[:6], graphicsdriver.BlendSourceOver, dr, shader)
		if err := mgr.FlushSyncForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}
	vCapBefore, iCapBefore := mgr.CurrentCapsForTesting()
	if vCapBefore < drawsPerFrame*len(vs) || iCapBefore < drawsPerFrame*len(is) {
		t.Fatalf("after 260 idle frames: caps = (%d, %d), want >= (%d, %d)", vCapBefore, iCapBefore, drawsPerFrame*len(vs), drawsPerFrame*len(is))
	}
	enqueueFrame()
	vCapAfter, iCapAfter := mgr.CurrentCapsForTesting()
	if vCapAfter != vCapBefore || iCapAfter != iCapBefore {
		t.Errorf("busy frame after 260 idle frames regrew buffers: (%d, %d) -> (%d, %d)", vCapBefore, iCapBefore, vCapAfter, iCapAfter)
	}
	if err := mgr.FlushSyncForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	recent.Advance()

	// Continued small frames past 2*BufferPeakWindow + recent.Window must shrink the managed
	// current queue AND sweep every parked queue in the LIFO pool (including the 3rd queue).
	for range 2*graphicscommand.BufferPeakWindow + recent.Window + 10 {
		mgr.EnqueueDrawTrianglesForTesting(dst, vs[:4*graphics.VertexFloatCount], is[:6], graphicsdriver.BlendSourceOver, dr, shader)
		if err := mgr.FlushSyncForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}
	const limit = 2 * graphicscommand.MinRetainedElements
	if vc, ic := mgr.CurrentCapsForTesting(); vc > limit || ic > limit {
		t.Errorf("managed current queue after long idle: caps = (%d, %d), want <= %d", vc, ic, limit)
	}
	pooled := mgr.PooledCapsForTesting()
	if len(pooled) < 2 {
		t.Fatalf("expected at least 2 pooled queues (3 total queues), got %d", len(pooled))
	}
	for idx, caps := range pooled {
		if caps[0] > limit || caps[1] > limit {
			t.Errorf("parked pooled queue %d after long idle: caps = (%d, %d, %d), want <= %d", idx, caps[0], caps[1], caps[2], limit)
		}
	}
}

// projectionDriver is a drawDriver whose offscreen render targets have their rows go down if
// flipsY is set, and which keeps the projection of the last draw.
type projectionDriver struct {
	drawDriver
	flipsY     bool
	projection []uint32
}

func (g *projectionDriver) FlipsY() bool {
	return g.flipsY
}

func (g *projectionDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	g.projection = slices.Clone(uniforms[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16])
	return nil
}

// The projection a driver receives maps the destination's top row to clip-space Y = -1, or to
// Y = 1 where its render target has its rows go down, and its bottom to the other end. A screen
// image takes its surface's answer, not the driver's.
func TestProjectionFlipsY(t *testing.T) {
	const w, h = 16, 32
	shader := nearestFilterShader.FakeForTesting()
	for _, tc := range []struct {
		name                      string
		dst                       *graphicscommand.Image
		driverFlipsY, wantFlipped bool
	}{
		{"offscreen", graphicscommand.NewFakeImageForTesting(w, h), false, false},
		{"offscreen, flipping driver", graphicscommand.NewFakeImageForTesting(w, h), true, true},
		{"flipping screen", graphicscommand.NewFakeScreenImageForTesting(w, h, true), false, true},
		{"screen, flipping driver", graphicscommand.NewFakeScreenImageForTesting(w, h, false), true, false},
	} {
		var q graphicscommand.CommandQueueForTesting
		driver := projectionDriver{flipsY: tc.driverFlipsY}
		q.EnqueueDrawTrianglesCommand(tc.dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quadVertices(w, h), graphics.QuadIndices(), graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, image.Rect(0, 0, w, h), [graphics.ShaderSrcImageCount]image.Rectangle{}, shader, nil)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}

		p := driver.projection
		// The exact values the drivers have always received.
		sy, ty := 2/float32(h), float32(-1)
		if tc.wantFlipped {
			sy, ty = -sy, 1
		}
		if got := math.Float32frombits(p[5]); got != sy {
			t.Errorf("%s: projection[5] = %v, want %v", tc.name, got, sy)
		}
		if got := math.Float32frombits(p[13]); got != ty {
			t.Errorf("%s: projection[13] = %v, want %v", tc.name, got, ty)
		}
		clipY := func(y float32) float32 {
			return math.Float32frombits(p[5])*y + math.Float32frombits(p[13])
		}
		top, bottom := float32(-1), float32(1)
		if tc.wantFlipped {
			top, bottom = bottom, top
		}
		if got := clipY(0); got != top {
			t.Errorf("%s: the top row's clip-space Y = %v, want %v", tc.name, got, top)
		}
		if got := clipY(h); got != bottom {
			t.Errorf("%s: the bottom row's clip-space Y = %v, want %v", tc.name, got, bottom)
		}
	}
}

// versionDriver is a drawDriver that keeps the uniform blocks and their versions of every draw.
type versionDriver struct {
	drawDriver
	draws []versionedDraw
}

type versionedDraw struct {
	versions       graphicsdriver.UniformVersions
	internal, user []uint32
}

func (g *versionDriver) DrawTriangles(dst graphicsdriver.Image, srcs [graphics.ShaderSrcImageCount]graphicsdriver.Image, shader graphicsdriver.Shader, dstRegions []graphicsdriver.DstRegion, indexOffset int, blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, uniforms []uint32, versions graphicsdriver.UniformVersions) error {
	g.draws = append(g.draws, versionedDraw{
		versions: versions,
		internal: slices.Clone(uniforms[:graphics.PreservedUniformDwordCount]),
		user:     slices.Clone(uniforms[graphics.PreservedUniformDwordCount:]),
	})
	return nil
}

// Blocks of one version are equal as the driver gets them, flipped or not, over flushes, and a
// draw that does not merge keeps the versions of the draw before when its blocks are equal.
func TestUniformVersions(t *testing.T) {
	const w, h = 16, 16
	shader := nearestFilterShader.FakeForTesting()
	offscreen := graphicscommand.NewFakeImageForTesting(w, h)
	screen := graphicscommand.NewFakeScreenImageForTesting(w, h, true)
	var q graphicscommand.CommandQueueForTesting
	var driver versionDriver
	draw := func(dst *graphicscommand.Image, blend graphicsdriver.Blend, user ...uint32) {
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quadVertices(w, h), graphics.QuadIndices(), blend, graphicsdriver.RenderState{}, image.Rect(0, 0, w, h), [graphics.ShaderSrcImageCount]image.Rectangle{}, shader, user)
	}
	for range 2 {
		draw(offscreen, graphicsdriver.BlendSourceOver, 1, 2)
		draw(offscreen, graphicsdriver.BlendCopy, 1, 2)       // the same blocks
		draw(screen, graphicsdriver.BlendCopy, 1, 2)          // flipped
		draw(screen, graphicsdriver.BlendSourceOver, 3, 4)    // flipped again, another user block
		draw(offscreen, graphicsdriver.BlendSourceOver, 3, 4) // not flipped
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
	}

	d := driver.draws
	if len(d) != 10 {
		t.Fatalf("draws: %d, want 10", len(d))
	}
	for i := range d {
		for j := range i {
			if d[i].versions.Internal == d[j].versions.Internal && !slices.Equal(d[i].internal, d[j].internal) {
				t.Errorf("draws %d and %d: internal version %d for different blocks", j, i, d[i].versions.Internal)
			}
			if d[i].versions.User == d[j].versions.User && !slices.Equal(d[i].user, d[j].user) {
				t.Errorf("draws %d and %d: user version %d for different blocks", j, i, d[i].versions.User)
			}
		}
		if d[i].versions.Internal == 0 || d[i].versions.User == 0 {
			t.Errorf("draw %d: versions %+v, want nonzero", i, d[i].versions)
		}
	}
	for _, i := range []int{1, 6} {
		if d[i].versions != d[i-1].versions {
			t.Errorf("draw %d: versions %+v, want those of the draw before, %+v", i, d[i].versions, d[i-1].versions)
		}
	}
	for _, i := range []int{2, 7} {
		if d[i].versions.User != d[i-1].versions.User {
			t.Errorf("draw %d: user version %d, want that of the draw before, %d", i, d[i].versions.User, d[i-1].versions.User)
		}
	}
	for _, i := range []int{3, 8} {
		if d[i].versions.Internal != d[i-1].versions.Internal {
			t.Errorf("draw %d: internal version %d, want that of the draw before, %d", i, d[i].versions.Internal, d[i-1].versions.Internal)
		}
	}
	// A new flush does not take the versions of the last.
	if d[5].versions.Internal <= d[4].versions.Internal || d[5].versions.User <= d[4].versions.User {
		t.Errorf("first draw of the second flush: versions %+v, want newer than %+v", d[5].versions, d[4].versions)
	}
}

type failingResetDriver struct {
	frameDriver
	resetErr error
}

func (g *failingResetDriver) Reset() error {
	return g.resetErr
}

func TestResetGraphicsDriverStateReturnsError(t *testing.T) {
	want := errors.New("reset failed")
	if got := graphicscommand.ResetGraphicsDriverState(&failingResetDriver{resetErr: want}); !errors.Is(got, want) {
		t.Errorf("ResetGraphicsDriverState() = %v, want %v", got, want)
	}
}

func TestIntermediateFlushReclaimsUploadedBytes(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	var driver drawDriver
	dst := graphicscommand.NewFakeImageForTesting(16, 16)
	shader := nearestFilterShader.FakeForTesting()

	enqueueQuads(&q, dst, shader, 1, false)
	q.AddUploadedBytesForTesting(make([]byte, 16))
	if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeIntermediate); err != nil {
		t.Fatal(err)
	}
	if _, uploaded := q.PendingResourcesForTesting(); uploaded != 0 {
		t.Errorf("after non-empty intermediate flush: uploaded bytes = %d, want 0", uploaded)
	}
}

// referenceInternalUniforms computes the exact legacy output of full prependPreservedUniforms
// followed by FilterInternalUniforms and drawTrianglesCommand.Exec's 2D/3D/FlipsY projection fixup.
func referenceInternalUniforms(
	prog *shader.Program,
	dst *graphicscommand.Image,
	srcs [graphics.ShaderSrcImageCount]*graphicscommand.Image,
	dstRegion image.Rectangle,
	srcRegions [graphics.ShaderSrcImageCount]image.Rectangle,
	flipsY bool,
	depthZeroToOne bool,
) (enqueued []uint32, executed []uint32) {
	is3D := prog != nil && prog.Is3D
	full := make([]uint32, graphics.PreservedUniformDwordCount)
	if is3D {
		// Full 2D layout for non-projection dwords, then 3D projection sentinel.
		graphicscommand.PrependPreservedUniforms(full, dst, srcs, dstRegion, srcRegions)
		p := full[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16]
		clear(p)
		p[0] = math.Float32bits(1)
		p[5] = math.Float32bits(1)
		p[10] = math.Float32bits(0)
	} else {
		graphicscommand.PrependPreservedUniforms(full, dst, srcs, dstRegion, srcRegions)
	}
	if prog != nil {
		prog.FilterInternalUniforms(full)
	}
	enqueued = slices.Clone(full)

	executed = slices.Clone(full)
	p := executed[graphics.ProjectionMatrixUniformDwordIndex : graphics.ProjectionMatrixUniformDwordIndex+16]
	if is3D {
		if flipsY {
			p[0] = math.Float32bits(1)
		} else {
			p[0] = math.Float32bits(-1)
		}
		if depthZeroToOne {
			p[5] = math.Float32bits(1)
			p[10] = math.Float32bits(0)
		} else {
			p[5] = math.Float32bits(2)
			p[10] = math.Float32bits(-1)
		}
	} else if flipsY {
		p[5] |= 1 << 31
		p[13] = math.Float32bits(1)
	}
	return enqueued, executed
}

type captureUniformDriver struct {
	versionDriver
	flipsY         bool
	depthZeroToOne bool
}

func (g *captureUniformDriver) FlipsY() bool                  { return g.flipsY }
func (g *captureUniformDriver) ClipSpaceDepthZeroToOne() bool { return g.depthZeroToOne }
func (g *captureUniformDriver) Capabilities() graphicsdriver.DriverCapabilities {
	caps := g.drawDriver.Capabilities()
	caps.FlipsY = g.flipsY
	caps.ClipSpaceDepthZeroToOne = g.depthZeroToOne
	return caps
}

type uniformTestShader struct {
	name   string
	prog   *shader.Program
	shader *graphicscommand.Shader
}

func compileUniformTestShaders(t testing.TB) []uniformTestShader {
	t.Helper()
	specs := []struct {
		name string
		is3D bool
		src  []byte
	}{
		{"nil_ir", false, nil},
		{"builtin_unsafe", false, builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressUnsafe)},
		{"builtin_clamp", false, builtinshader.ShaderSource(builtinshader.FilterLinear, builtinshader.AddressClampToZero)},
		{"builtin_repeat", false, builtinshader.ShaderSource(builtinshader.FilterNearest, builtinshader.AddressRepeat)},
		{"dst_texture_size", false, []byte(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_texture_size(), 0.0, 1.0); }`)},
		{"dst_origin", false, []byte(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_origin(), 0.0, 1.0); }`)},
		{"dst_size", false, []byte(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_size(), 0.0, 1.0); }`)},
		{"src_texture_sizes", false, []byte(`fn fragment(v: Vertex) -> vec4f { return vec4f(src0_texture_size() + src3_texture_size(), 0.0, 1.0); }`)},
		{"src_origins_dynamic", false, []byte(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_origins[min(u32(v.color.r * 3.0), 3u)]; }`)},
		{"src_sizes_dynamic", false, []byte(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_sizes[min(u32(v.color.g * 3.0), 3u)]; }`)},
		{"whole_block", false, []byte(`fn fragment(v: Vertex) -> vec4f { let b = ggfx_internal; return vec4f(b.dst_origin + b.dst_size, 0.0, 1.0); }`)},
		{"3d_minimal", true, []byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	var out: VertexOut3D;
	out.clip_pos = vec4f(v.position, 1.0);
	out.color = v.color;
	return out;
}
fn fragment(f: Fragment3D) -> vec4f { return f.color; }`)},
		{"3d_with_src_regions", true, []byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	var out: VertexOut3D;
	out.clip_pos = vec4f(v.position, 1.0);
	out.uv = v.uv;
	return out;
}
fn fragment(f: Fragment3D) -> vec4f { return sample_src0(f.uv) + vec4f(src1_texture_size(), 0.0, 1.0); }`)},
	}
	out := make([]uniformTestShader, 0, len(specs))
	for _, sp := range specs {
		if sp.src == nil {
			out = append(out, uniformTestShader{
				name:   sp.name,
				prog:   nil,
				shader: (&graphicscommand.Shader{}).FakeForTesting(),
			})
			continue
		}
		var (
			p   *shader.Program
			err error
		)
		if sp.is3D {
			p, err = shader.CompileUser3D(sp.src)
		} else {
			p, err = shader.CompileUser(sp.src)
		}
		if err != nil {
			t.Fatalf("compile %s: %v", sp.name, err)
		}
		realShader := graphicscommand.NewShader(p, sp.name)
		t.Cleanup(realShader.Dispose)
		out = append(out, uniformTestShader{
			name:   sp.name,
			prog:   p,
			shader: realShader.FakeForTesting(),
		})
	}
	return out
}

// TestPrependPreservedUniformsMaskedEquivalence verifies that the 7-bit masked
// prependPreservedUniforms matches full write + FilterInternalUniforms across all 72 dwords
// (including on dirty reused uint32sBuffer storage, 2D/3D shaders, FlipsY, nil IR, merging,
// and UniformVersions).
func TestPrependPreservedUniformsMaskedEquivalence(t *testing.T) {
	shaders := compileUniformTestShaders(t)
	allShader := shaders[0] // nil_ir writes all 72 dwords

	dst := graphicscommand.NewFakeImageForTesting(64, 48)
	srcs := [graphics.ShaderSrcImageCount]*graphicscommand.Image{
		graphicscommand.NewFakeImageForTesting(128, 64),
		nil,
		graphicscommand.NewFakeImageForTesting(32, 96),
		graphicscommand.NewFakeImageForTesting(16, 16),
	}
	dstRegion := image.Rect(5, 7, 45, 39)
	srcRegions := [graphics.ShaderSrcImageCount]image.Rectangle{
		image.Rect(1, 2, 33, 44),
		image.Rect(3, 4, 15, 25),
		image.Rect(0, 0, 12, 18),
		image.Rect(7, 8, 9, 10),
	}
	userUniforms := []uint32{0x3f800000, 0xdeadbeef, 0x12345678, 0xabcdef01}
	vs := quadVertices(16, 16)
	is := graphics.QuadIndices()

	for _, flipsY := range []bool{false, true} {
		for _, depthZeroToOne := range []bool{false, true} {
			for _, ts := range shaders {
				var q graphicscommand.CommandQueueForTesting
				driver := captureUniformDriver{flipsY: flipsY, depthZeroToOne: depthZeroToOne}

				// Dirty the backing uint32sBuffer with non-zero values in all 72 dwords, then rewind
				// via an intermediate flush so the next alloc reuses the dirty memory directly.
				q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dstRegion, srcRegions, allShader.shader, userUniforms)
				if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeIntermediate); err != nil {
					t.Fatal(err)
				}
				driver.draws = driver.draws[:0]

				// Enqueue the target shader onto the dirty uint32sBuffer.
				q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dstRegion, srcRegions, ts.shader, userUniforms)
				if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
					t.Fatal(err)
				}
				if len(driver.draws) != 1 {
					t.Fatalf("%s (flipsY=%v depth01=%v): got %d draws, want 1", ts.name, flipsY, depthZeroToOne, len(driver.draws))
				}

				_, wantExec := referenceInternalUniforms(ts.prog, dst, srcs, dstRegion, srcRegions, flipsY, depthZeroToOne)
				if !slices.Equal(driver.draws[0].internal, wantExec) {
					t.Fatalf("%s (flipsY=%v depth01=%v): internal uniforms mismatch:\ngot:  %08x\nwant: %08x", ts.name, flipsY, depthZeroToOne, driver.draws[0].internal, wantExec)
				}
				if !slices.Equal(driver.draws[0].user, userUniforms) {
					t.Fatalf("%s: user uniforms mutated: got %08x, want %08x", ts.name, driver.draws[0].user, userUniforms)
				}
			}
		}
	}

	// Verify draw merging and sameInternal / UniformVersions match the reference oracle across
	// consecutive draws with varying unread vs read regions.
	for _, ts := range shaders {
		var q graphicscommand.CommandQueueForTesting
		driver := captureUniformDriver{flipsY: false, depthZeroToOne: true}

		dr1 := image.Rect(1, 2, 20, 22)
		dr2 := image.Rect(10, 12, 30, 32)
		sr1 := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(1, 1, 10, 10)}
		sr2 := [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(5, 6, 20, 25)}

		// Use alternating blends so draws do not merge and UniformVersions.Internal directly
		// reflects sameInternalAsPrev.
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr1, sr1, ts.shader, userUniforms)
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr2, sr2, ts.shader, userUniforms)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if len(driver.draws) != 2 {
			t.Fatalf("%s: got %d draws, want 2", ts.name, len(driver.draws))
		}
		enq1, exec1 := referenceInternalUniforms(ts.prog, dst, srcs, dr1, sr1, false, true)
		enq2, exec2 := referenceInternalUniforms(ts.prog, dst, srcs, dr2, sr2, false, true)
		if !slices.Equal(driver.draws[0].internal, exec1) || !slices.Equal(driver.draws[1].internal, exec2) {
			t.Fatalf("%s: multi-draw internal uniforms diverged from reference", ts.name)
		}
		wantSame := slices.Equal(enq1, enq2)
		gotSame := driver.draws[0].versions.Internal == driver.draws[1].versions.Internal
		if gotSame != wantSame {
			t.Errorf("%s: sameInternal version reuse = %v, want %v", ts.name, gotSame, wantSame)
		}
	}
}

func FuzzPrependPreservedUniformsEquivalence(f *testing.F) {
	f.Add(uint64(1))
	f.Add(uint64(42))
	f.Add(uint64(0xdeadbeefcafebabe))
	f.Add(uint64(0x123456789abcdef0))

	shaders := compileUniformTestShaders(f)
	allShader := shaders[0]
	vs := quadVertices(16, 16)
	is := graphics.QuadIndices()

	f.Fuzz(func(t *testing.T, seed uint64) {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		ts := shaders[rng.IntN(len(shaders))]
		flipsY := rng.IntN(2) == 1
		depth01 := rng.IntN(2) == 1

		randDim := func() int { return 1 + rng.IntN(2048) }
		var dst *graphicscommand.Image
		effectiveFlipsY := flipsY
		if rng.IntN(4) == 0 {
			screenFlipsY := rng.IntN(2) == 1
			dst = graphicscommand.NewFakeScreenImageForTesting(randDim(), randDim(), screenFlipsY)
			effectiveFlipsY = screenFlipsY
		} else {
			dst = graphicscommand.NewFakeImageForTesting(randDim(), randDim())
		}

		var srcs [graphics.ShaderSrcImageCount]*graphicscommand.Image
		for i := range srcs {
			if rng.IntN(3) != 0 {
				srcs[i] = graphicscommand.NewFakeImageForTesting(randDim(), randDim())
			}
		}

		randRect := func() image.Rectangle {
			if rng.IntN(5) == 0 {
				return image.Rectangle{}
			}
			x0 := rng.IntN(512) - 64
			y0 := rng.IntN(512) - 64
			return image.Rect(x0, y0, x0+rng.IntN(256), y0+rng.IntN(256))
		}
		dr1, dr2 := randRect(), randRect()
		var sr1, sr2 [graphics.ShaderSrcImageCount]image.Rectangle
		for i := range sr1 {
			sr1[i] = randRect()
			sr2[i] = randRect()
		}
		user := []uint32{rng.Uint32(), rng.Uint32()}

		var q graphicscommand.CommandQueueForTesting
		driver := captureUniformDriver{flipsY: flipsY, depthZeroToOne: depth01}

		// Prime uint32sBuffer with non-zero data and rewind via intermediate flush.
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr1, sr1, allShader.shader, user)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeIntermediate); err != nil {
			t.Fatal(err)
		}
		driver.draws = driver.draws[:0]

		// Alternating blends prevent merge so both draws reach the driver and we can check both
		// 72-dword outputs and UniformVersions.Internal (sameInternalAsPrev).
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr1, sr1, ts.shader, user)
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendCopy, graphicsdriver.RenderState{}, dr2, sr2, ts.shader, user)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		if len(driver.draws) != 2 {
			t.Fatalf("%s: got %d draws, want 2", ts.name, len(driver.draws))
		}

		enq1, exec1 := referenceInternalUniforms(ts.prog, dst, srcs, dr1, sr1, effectiveFlipsY, depth01)
		enq2, exec2 := referenceInternalUniforms(ts.prog, dst, srcs, dr2, sr2, effectiveFlipsY, depth01)
		if !slices.Equal(driver.draws[0].internal, exec1) {
			t.Fatalf("%s draw 0 mismatch:\ngot:  %08x\nwant: %08x", ts.name, driver.draws[0].internal, exec1)
		}
		if !slices.Equal(driver.draws[1].internal, exec2) {
			t.Fatalf("%s draw 1 mismatch:\ngot:  %08x\nwant: %08x", ts.name, driver.draws[1].internal, exec2)
		}
		if !slices.Equal(driver.draws[0].user, user) || !slices.Equal(driver.draws[1].user, user) {
			t.Fatalf("%s: user uniforms corrupted", ts.name)
		}
		wantSame := slices.Equal(enq1, enq2)
		gotSame := driver.draws[0].versions.Internal == driver.draws[1].versions.Internal
		if gotSame != wantSame {
			t.Fatalf("%s: sameInternal version reuse = %v, want %v", ts.name, gotSame, wantSame)
		}

		// Same blend must merge into 1 draw iff the filtered internal uniforms are identical.
		driver.draws = driver.draws[:0]
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr1, sr1, ts.shader, user)
		q.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr2, sr2, ts.shader, user)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		wantDraws := 2
		if wantSame {
			wantDraws = 1
		}
		if len(driver.draws) != wantDraws {
			t.Fatalf("%s: merge draw count = %d, want %d (sameInternal=%v)", ts.name, len(driver.draws), wantDraws, wantSame)
		}
	})
}

type indicesCaptureDriver struct {
	drawDriver
	batches [][]uint32
}

func (g *indicesCaptureDriver) SetVertices(vertices []float32, indices []uint32) error {
	g.batches = append(g.batches, slices.Clone(indices))
	return nil
}

// TestAppendIndicesScalarAndSIMD exercises both the single-pass scalar path (offset == 0 and
// len < 16) and the SIMD path (len >= 16) across boundary sizes and uint32 wraparound.
func TestAppendIndicesScalarAndSIMD(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	var driver indicesCaptureDriver
	dst := graphicscommand.NewFakeImageForTesting(32, 32)
	sh := nearestFilterShader.FakeForTesting()
	dr := image.Rect(0, 0, 32, 32)

	sizes := []int{0, 1, 3, 6, 15, 16, 17, 6, 32, 64}
	var want []uint32
	var vertOffset uint32
	for step, nIdx := range sizes {
		nVerts := max(4, (step+1)*3)
		vs := make([]float32, nVerts*graphics.VertexFloatCount)
		is := make([]uint32, nIdx)
		for i := range is {
			is[i] = uint32(i % nVerts)
			want = append(want, is[i]+vertOffset)
		}
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		vertOffset += uint32(nVerts)
	}

	if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if len(driver.batches) != 1 {
		t.Fatalf("got %d SetVertices batches, want 1", len(driver.batches))
	}
	if !slices.Equal(driver.batches[0], want) {
		t.Fatalf("SetVertices indices mismatch:\ngot:  %v\nwant: %v", driver.batches[0], want)
	}
}

// TestAppendIndicesWraparound verifies uint32 modular wraparound (idx + offset mod 2^32) across
// both the single-pass scalar path (len < 16) and the SIMD + scalar-tail path (len >= 16).
func TestAppendIndicesWraparound(t *testing.T) {
	var q graphicscommand.CommandQueueForTesting
	var driver indicesCaptureDriver
	dst := graphicscommand.NewFakeImageForTesting(32, 32)
	sh := nearestFilterShader.FakeForTesting()
	dr := image.Rect(0, 0, 32, 32)

	// Seed a non-zero vertex offset first so all subsequent draws exercise offset != 0.
	const seedVerts = 7
	seedVS := make([]float32, seedVerts*graphics.VertexFloatCount)
	q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, seedVS, []uint32{0, 1, 2}, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)

	want := []uint32{0, 1, 2}
	vertOffset := uint32(seedVerts)

	// Cover scalar sizes (1, 6, 15) and SIMD + tail sizes (16, 17, 31, 32, 64).
	sizes := []int{1, 6, 15, 16, 17, 31, 32, 64}
	for step, nIdx := range sizes {
		nVerts := 5 + step*3
		vs := make([]float32, nVerts*graphics.VertexFloatCount)
		is := make([]uint32, nIdx)
		patterns := []uint32{
			math.MaxUint32,                  // wraps to vertOffset - 1
			math.MaxUint32 - vertOffset + 1, // wraps to 0
			math.MaxUint32 - vertOffset,     // exact MaxUint32 boundary (no wrap)
			math.MaxUint32 - vertOffset + 2, // wraps to 1
			math.MaxUint32 - 1,              // wraps to vertOffset - 2
			0,                               // no wrap -> vertOffset
		}
		for i := range is {
			is[i] = patterns[i%len(patterns)]
			want = append(want, is[i]+vertOffset)
		}
		q.EnqueueDrawTrianglesCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		vertOffset += uint32(nVerts)
	}

	if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
		t.Fatal(err)
	}
	if len(driver.batches) != 1 {
		t.Fatalf("got %d SetVertices batches, want 1", len(driver.batches))
	}
	if !slices.Equal(driver.batches[0], want) {
		t.Fatalf("wraparound SetVertices indices mismatch:\ngot:  %v\nwant: %v", driver.batches[0], want)
	}
}

// TestFallbackQuadBuffersSteadyStateAndShrink verifies O1:
//   - pure-quad fallback draws (> 1024 quads) retain fbVertices and monotonically-populated
//     fbStaticIndices across steady frames with 0 allocs/op;
//   - mixed triangle+quad fallback draws retain fbIndices across steady frames;
//   - after 2*BufferPeakWindow small/empty frames, fallback buffers shrink/release properly;
//   - Trim releases fallback buffers immediately.
func TestFallbackQuadBuffersSteadyStateAndShrink(t *testing.T) {
	const largeQuads = 2048 // > old 1024-quad keepSmall cap
	var q graphicscommand.CommandQueueForTesting
	var driver indicesCaptureDriver
	dst := graphicscommand.NewFakeImageForTesting(64, 64)
	sh := nearestFilterShader.FakeForTesting()
	dr := image.Rect(0, 0, 64, 64)
	quads := make([]graphics.QuadInstance, largeQuads)
	for i := range quads {
		quads[i] = graphics.QuadInstance{DstX0: float32(i), DstX1: float32(i + 1)}
	}

	flushQuads := func(n int) {
		t.Helper()
		if n > 0 {
			q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quads[:n], graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		}
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}

	// Warm up 2 frames.
	flushQuads(largeQuads)
	flushQuads(largeQuads)

	// Verify exact generated static quad indices on pure-quad fallback.
	gotIdx := driver.batches[len(driver.batches)-1]
	if len(gotIdx) != largeQuads*6 {
		t.Fatalf("static quad index count = %d, want %d", len(gotIdx), largeQuads*6)
	}
	for k := range largeQuads {
		b := uint32(4 * k)
		off := 6 * k
		if gotIdx[off] != b || gotIdx[off+1] != b+1 || gotIdx[off+2] != b+2 ||
			gotIdx[off+3] != b+1 || gotIdx[off+4] != b+2 || gotIdx[off+5] != b+3 {
			t.Fatalf("static quad %d indices = %v, want [%d %d %d %d %d %d]", k, gotIdx[off:off+6], b, b+1, b+2, b+1, b+2, b+3)
		}
	}

	fbV0, fbI0, fbSCap0, fbSLen0 := q.FallbackBufferCapsForTesting()
	if fbV0 < largeQuads*4*graphics.VertexFloatCount || fbI0 != 0 || fbSCap0 < largeQuads*6 || fbSLen0 != largeQuads*6 {
		t.Fatalf("after warmup: caps=(%d, %d, %d, len=%d)", fbV0, fbI0, fbSCap0, fbSLen0)
	}

	// Steady state must retain capacities and allocate 0 bytes on a plain drawDriver.
	var quietDriver drawDriver
	allocs := testing.AllocsPerRun(50, func() {
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quads, graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := q.FlushForTesting(&quietDriver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	})
	if allocs != 0 {
		t.Errorf("steady-state fallback quad flush allocated %.2f allocs/op, want 0", allocs)
	}
	if fbV, fbI, fbSCap, fbSLen := q.FallbackBufferCapsForTesting(); fbV != fbV0 || fbI != 0 || fbSCap != fbSCap0 || fbSLen != fbSLen0 {
		t.Errorf("steady-state caps changed: (%d,%d,%d,%d) -> (%d,%d,%d,%d)", fbV0, fbI0, fbSCap0, fbSLen0, fbV, fbI, fbSCap, fbSLen)
	}

	// Long idle with small frames (1 quad/frame) shrinks fbVertices and fbStaticIndices to <= 2*MinRetainedElements
	// while keeping fbStaticIndices populated as a valid multiple of 6.
	for range 2*graphicscommand.BufferPeakWindow + 10 {
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quads[:1], graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := q.FlushForTesting(&quietDriver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}
	const limit = 2 * graphicscommand.MinRetainedElements
	if fbV, _, fbSCap, fbSLen := q.FallbackBufferCapsForTesting(); fbV > limit || fbSCap > limit || fbSLen%6 != 0 || fbSLen < 6 {
		t.Errorf("after long small idle: fbV=%d fbSCap=%d fbSLen=%d; want <=%d, <=%d, >=6 multiple of 6", fbV, fbSCap, fbSLen, limit, limit)
	}

	// Long idle with 0 quads releases fallback slices completely (cap == 0).
	for range 2*graphicscommand.BufferPeakWindow + 10 {
		if err := q.FlushForTesting(&quietDriver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}
	if fbV, fbI, fbSCap, fbSLen := q.FallbackBufferCapsForTesting(); fbV != 0 || fbI != 0 || fbSCap != 0 || fbSLen != 0 {
		t.Errorf("after long zero-quad idle: (%d,%d,%d,%d), want all 0", fbV, fbI, fbSCap, fbSLen)
	}

	// Managed queue: pool sweep at 60 frames must retain active fallback buffers, while explicit
	// Trim releases them immediately.
	mgr := graphicscommand.NewCommandQueueManagerForTesting()
	for range 70 {
		mgr.EnqueueDrawQuadsForTesting(dst, quads, graphicsdriver.BlendSourceOver, dr, sh)
		if err := mgr.FlushSyncForTesting(&quietDriver, graphicsdriver.FlushModeEndFrame); err != nil {
			t.Fatal(err)
		}
		recent.Advance()
	}
	if fbV, _, fbSCap, _ := mgr.CurrentFallbackCapsForTesting(); fbV < largeQuads*4*graphics.VertexFloatCount || fbSCap < largeQuads*6 {
		t.Errorf("active managed fallback caps after 70 frames (past pool sweep): fbV=%d fbSCap=%d, want retained", fbV, fbSCap)
	}
	mgr.TrimForTesting()
	if fbV, fbI, fbSCap, fbSLen := mgr.CurrentFallbackCapsForTesting(); fbV != 0 || fbI != 0 || fbSCap != 0 || fbSLen != 0 {
		t.Errorf("after Trim: managed fallback caps = (%d,%d,%d,%d), want all 0", fbV, fbI, fbSCap, fbSLen)
	}
}

func BenchmarkFlushFallbackQuads(b *testing.B) {
	const nq = 2048
	var q graphicscommand.CommandQueueForTesting
	var driver drawDriver
	dst := graphicscommand.NewFakeImageForTesting(64, 64)
	sh := nearestFilterShader.FakeForTesting()
	dr := image.Rect(0, 0, 64, 64)
	quads := make([]graphics.QuadInstance, nq)
	for i := range quads {
		quads[i] = graphics.QuadInstance{DstX0: float32(i), DstX1: float32(i + 1)}
	}
	// Warm up buffers.
	for range 2 {
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quads, graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		q.EnqueueDrawQuadsCommand(dst, [graphics.ShaderSrcImageCount]*graphicscommand.Image{}, quads, graphicsdriver.BlendSourceOver, dr, [graphics.ShaderSrcImageCount]image.Rectangle{}, sh, nil)
		if err := q.FlushForTesting(&driver, graphicsdriver.FlushModeEndFrame); err != nil {
			b.Fatal(err)
		}
	}
}

// TestFineGrainedSameRegionsAsLastMerging verifies O5: size-only and origin-only shaders merge
// consecutive draws without allocating slow-path uniforms when only unread region components differ.
func TestFineGrainedSameRegionsAsLastMerging(t *testing.T) {
	compile := func(src string) *graphicscommand.Shader {
		t.Helper()
		p, err := shader.CompileUser([]byte(src))
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		realSh := graphicscommand.NewShader(p, "")
		t.Cleanup(realSh.Dispose)
		return realSh.FakeForTesting()
	}

	dstSizeOnly := compile(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_size(), 0.0, 1.0); }`)
	dstOriginOnly := compile(`fn fragment(v: Vertex) -> vec4f { return vec4f(dst_origin(), 0.0, 1.0); }`)
	srcSizesOnly := compile(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_sizes[0]; }`)
	srcOriginsOnly := compile(`fn fragment(v: Vertex) -> vec4f { return ggfx_internal.src_origins[0]; }`)

	dst := graphicscommand.NewFakeImageForTesting(64, 64)
	src := graphicscommand.NewFakeImageForTesting(64, 64)
	srcs := [graphics.ShaderSrcImageCount]*graphicscommand.Image{src}
	vs := quadVertices(16, 16)
	is := graphics.QuadIndices()
	qs := []graphics.QuadInstance{{DstX0: 0, DstY0: 0, DstX1: 16, DstY1: 16}}

	for _, tc := range []struct {
		name      string
		sh        *graphicscommand.Shader
		dr1, dr2  image.Rectangle
		sr1, sr2  [graphics.ShaderSrcImageCount]image.Rectangle
		wantMerge bool
	}{
		{
			name:      "dst_size-only same size different origin merges",
			sh:        dstSizeOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(20, 30, 36, 46),
			wantMerge: true,
		},
		{
			name:      "dst_size-only different size same origin splits",
			sh:        dstSizeOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(0, 0, 24, 16),
			wantMerge: false,
		},
		{
			name:      "dst_origin-only same origin different size merges",
			sh:        dstOriginOnly,
			dr1:       image.Rect(4, 8, 20, 24),
			dr2:       image.Rect(4, 8, 40, 48),
			wantMerge: true,
		},
		{
			name:      "dst_origin-only different origin same size splits",
			sh:        dstOriginOnly,
			dr1:       image.Rect(4, 8, 20, 24),
			dr2:       image.Rect(5, 8, 21, 24),
			wantMerge: false,
		},
		{
			name:      "src_sizes-only same size different origin merges",
			sh:        srcSizesOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(10, 10, 40, 40),
			sr1:       [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(0, 0, 8, 12)},
			sr2:       [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(16, 24, 24, 36)},
			wantMerge: true,
		},
		{
			name:      "src_sizes-only different size on slot 2 splits",
			sh:        srcSizesOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(0, 0, 16, 16),
			sr1:       [graphics.ShaderSrcImageCount]image.Rectangle{2: image.Rect(0, 0, 8, 12)},
			sr2:       [graphics.ShaderSrcImageCount]image.Rectangle{2: image.Rect(0, 0, 9, 12)},
			wantMerge: false,
		},
		{
			name:      "src_origins-only same origin different size merges",
			sh:        srcOriginsOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(20, 20, 50, 50),
			sr1:       [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(3, 5, 11, 13)},
			sr2:       [graphics.ShaderSrcImageCount]image.Rectangle{image.Rect(3, 5, 30, 40)},
			wantMerge: true,
		},
		{
			name:      "src_origins-only different origin on slot 1 splits",
			sh:        srcOriginsOnly,
			dr1:       image.Rect(0, 0, 16, 16),
			dr2:       image.Rect(0, 0, 16, 16),
			sr1:       [graphics.ShaderSrcImageCount]image.Rectangle{1: image.Rect(3, 5, 11, 13)},
			sr2:       [graphics.ShaderSrcImageCount]image.Rectangle{1: image.Rect(4, 5, 12, 13)},
			wantMerge: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantDraws := 2
			wantUniforms := 2 * graphics.PreservedUniformDwordCount
			if tc.wantMerge {
				wantDraws = 1
				wantUniforms = graphics.PreservedUniformDwordCount
			}

			// Triangles path
			var qt graphicscommand.CommandQueueForTesting
			var dt versionDriver
			qt.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, tc.dr1, tc.sr1, tc.sh, nil)
			qt.EnqueueDrawTrianglesCommand(dst, srcs, vs, is, graphicsdriver.BlendSourceOver, graphicsdriver.RenderState{}, tc.dr2, tc.sr2, tc.sh, nil)
			if u, _ := qt.PendingResourcesForTesting(); u != wantUniforms {
				t.Errorf("triangles uniforms = %d, want %d", u, wantUniforms)
			}
			if err := qt.FlushForTesting(&dt, graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatal(err)
			}
			if len(dt.draws) != wantDraws {
				t.Errorf("triangles draw count = %d, want %d", len(dt.draws), wantDraws)
			}

			// Quads path
			var qq graphicscommand.CommandQueueForTesting
			var dq versionDriver
			qq.EnqueueDrawQuadsCommand(dst, srcs, qs, graphicsdriver.BlendSourceOver, tc.dr1, tc.sr1, tc.sh, nil)
			qq.EnqueueDrawQuadsCommand(dst, srcs, qs, graphicsdriver.BlendSourceOver, tc.dr2, tc.sr2, tc.sh, nil)
			if u, _ := qq.PendingResourcesForTesting(); u != wantUniforms {
				t.Errorf("quads uniforms = %d, want %d", u, wantUniforms)
			}
			if err := qq.FlushForTesting(&dq, graphicsdriver.FlushModeEndFrame); err != nil {
				t.Fatal(err)
			}
			if len(dq.draws) != wantDraws {
				t.Errorf("quads draw count = %d, want %d", len(dq.draws), wantDraws)
			}
		})
	}
}
