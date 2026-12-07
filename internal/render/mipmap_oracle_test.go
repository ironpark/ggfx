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

package render

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"sync"
	"testing"

	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

// mipmapSentinelColor is an opaque magenta color written exclusively outside the active
// sub-image rectangle. Pixels inside the sub-image keep R == 0 and B == 0 so any non-zero
// red or blue channel in the rendered output proves out-of-bounds sentinel bleeding.
var mipmapSentinelColor = [4]byte{0xff, 0x00, 0xff, 0xff}

var (
	linearClampToZeroShader = sync.OnceValue(func() *atlas.Shader {
		return mustCompileBuiltinAtlasShader(builtinshader.FilterLinear, builtinshader.AddressClampToZero, "linear-clamp-to-zero")
	})
	linearRepeatShader = sync.OnceValue(func() *atlas.Shader {
		return mustCompileBuiltinAtlasShader(builtinshader.FilterLinear, builtinshader.AddressRepeat, "linear-repeat")
	})
)

func mustCompileBuiltinAtlasShader(filter builtinshader.Filter, addr builtinshader.Address, name string) *atlas.Shader {
	ir, err := shader.CompileUser(builtinshader.ShaderSource(filter, addr))
	if err != nil {
		panic(fmt.Sprintf("render: compiling builtin shader %s failed: %v", name, err))
	}
	return atlas.NewShader(ir, name)
}

// cpuRGBAImage is a pure-CPU RGBA8 (premultiplied) image used as the reference oracle
// for floor(w/2) box-filter mipmap chains and builtin linear filtering.
type cpuRGBAImage struct {
	width  int
	height int
	pixels []byte
}

func newCPURGBAImage(width, height int) *cpuRGBAImage {
	return &cpuRGBAImage{
		width:  width,
		height: height,
		pixels: make([]byte, 4*width*height),
	}
}

func (img *cpuRGBAImage) at(x, y int) [4]byte {
	off := 4 * (y*img.width + x)
	return [4]byte{img.pixels[off], img.pixels[off+1], img.pixels[off+2], img.pixels[off+3]}
}

func (img *cpuRGBAImage) set(x, y int, c [4]byte) {
	off := 4 * (y*img.width + x)
	img.pixels[off] = c[0]
	img.pixels[off+1] = c[1]
	img.pixels[off+2] = c[2]
	img.pixels[off+3] = c[3]
}

// fillSentinelAndSubImage fills pixels outside sub with mipmapSentinelColor (magenta)
// and fills pixels inside sub with a spatially varying pure-green pattern (R=0, B=0, A=255)
// so both sentinel leakage (R>0 || B>0) and linear-filtering inaccuracies are detectable.
func (img *cpuRGBAImage) fillSentinelAndSubImage(sub image.Rectangle, seed uint64) {
	for y := range img.height {
		for x := range img.width {
			if !image.Pt(x, y).In(sub) {
				img.set(x, y, mipmapSentinelColor)
				continue
			}
			lx := uint64(x - sub.Min.X)
			ly := uint64(y - sub.Min.Y)
			// Deterministic non-uniform pattern in [32, 240] so 2x2 averages and
			// bilinear weights produce distinct values across neighbors.
			h := (lx*37 + ly*73 + (lx^ly)*19 + seed*131) % 209
			g := byte(32 + h)
			img.set(x, y, [4]byte{0x00, g, 0x00, 0xff})
		}
	}
}

// downsampleBox2x2 computes the next floor(w/2) x floor(h/2) mipmap level via a 2x2 box filter
// matching render.(*Image).level on even-sized parents.
func (img *cpuRGBAImage) downsampleBox2x2() *cpuRGBAImage {
	dstW := img.width / 2
	dstH := img.height / 2
	if dstW == 0 || dstH == 0 {
		return nil
	}
	dst := newCPURGBAImage(dstW, dstH)
	for y := range dstH {
		for x := range dstW {
			c00 := img.at(2*x, 2*y)
			c10 := img.at(2*x+1, 2*y)
			c01 := img.at(2*x, 2*y+1)
			c11 := img.at(2*x+1, 2*y+1)
			var out [4]byte
			for ch := range 4 {
				avg := (float64(c00[ch]) + float64(c10[ch]) + float64(c01[ch]) + float64(c11[ch])) / 4.0
				out[ch] = uint8(math.Round(avg))
			}
			dst.set(x, y, out)
		}
	}
	return dst
}

// downsampleRenderLevel mirrors render.(*Image).level's actual GPU downsampling pass
// (QuadVerticesFromSrcAndMatrix at 0.5x scale + atlas.LinearFilterShader). On even-sized
// dimensions this is identical to downsampleBox2x2; on odd-sized dimensions it reproduces
// the exact destination vertex snapping from graphics.QuadVerticesFromSrcAndMatrix while
// still keeping every bilinear tap strictly inside {2*x, 2*x+1} x {2*y, 2*y+1}.
func (img *cpuRGBAImage) downsampleRenderLevel() *cpuRGBAImage {
	dstW := img.width / 2
	dstH := img.height / 2
	if dstW == 0 || dstH == 0 {
		return nil
	}
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromSrcAndMatrix(vs[:], 0, 0, float32(img.width), float32(img.height), 0.5, 0, 0, 0.5, 0, 0, 1, 1, 1, 1)
	adjW := float64(vs[graphics.VertexFloatCount])
	adjH := float64(vs[2*graphics.VertexFloatCount+1])
	srcRegion := image.Rect(0, 0, img.width, img.height)

	dst := newCPURGBAImage(dstW, dstH)
	for y := range dstH {
		sy := (float64(y) + 0.5) / adjH * float64(img.height)
		for x := range dstW {
			sx := (float64(x) + 0.5) / adjW * float64(img.width)
			dst.set(x, y, cpuSampleLinear(img, sx, sy, srcRegion, builtinshader.AddressUnsafe))
		}
	}
	return dst
}

// buildRenderCPUMipmapChain constructs level 0..maxLevel matching render.(*Image).level
// on both even- and odd-sized parents.
func buildRenderCPUMipmapChain(base *cpuRGBAImage, maxLevel int) []*cpuRGBAImage {
	chain := []*cpuRGBAImage{base}
	cur := base
	for range maxLevel {
		next := cur.downsampleRenderLevel()
		if next == nil {
			break
		}
		chain = append(chain, next)
		cur = next
	}
	return chain
}

// buildCPUMipmapChain constructs level 0..maxLevel using the floor(w/2) 2x2 box-filter chain.
func buildCPUMipmapChain(base *cpuRGBAImage, maxLevel int) []*cpuRGBAImage {
	chain := []*cpuRGBAImage{base}
	cur := base
	for range maxLevel {
		next := cur.downsampleBox2x2()
		if next == nil {
			break
		}
		chain = append(chain, next)
		cur = next
	}
	return chain
}

// detectSentinelBleed reports whether any pixel in pixels (width x height RGBA8) contains
// non-zero red or blue energy from mipmapSentinelColor.
func detectSentinelBleed(pixels []byte, width, height int) (leaked bool, x, y int, got [4]byte) {
	for py := range height {
		for px := range width {
			off := 4 * (py*width + px)
			r, g, b, a := pixels[off], pixels[off+1], pixels[off+2], pixels[off+3]
			if r > 0 || b > 0 {
				return true, px, py, [4]byte{r, g, b, a}
			}
		}
	}
	return false, 0, 0, [4]byte{}
}

// cpuMipLevelHasSentinelBleed inspects the scaledRegion texels at level in chain for any
// sentinel channel leakage.
func cpuMipLevelHasSentinelBleed(chain []*cpuRGBAImage, level int, scaledRegion image.Rectangle) (bool, image.Point, [4]byte) {
	if level < 0 || level >= len(chain) {
		return false, image.Point{}, [4]byte{}
	}
	lvl := chain[level]
	for y := scaledRegion.Min.Y; y < scaledRegion.Max.Y; y++ {
		for x := scaledRegion.Min.X; x < scaledRegion.Max.X; x++ {
			if x < 0 || y < 0 || x >= lvl.width || y >= lvl.height {
				continue
			}
			c := lvl.at(x, y)
			if c[0] > 0 || c[2] > 0 {
				return true, image.Pt(x, y), c
			}
		}
	}
	return false, image.Point{}, [4]byte{}
}

// isSubImageAlignedForMipLevel implements the §2.1(3) 2^L grid alignment invariant:
// sub's bounds must be exact multiples of 2^level and lie completely inside the coverage
// produced by the floor(w/2) chain at level.
func isSubImageAlignedForMipLevel(sub image.Rectangle, parentW, parentH, level int) bool {
	if level <= 0 || sub.Empty() {
		return true
	}
	mask := (1 << level) - 1
	if sub.Min.X&mask != 0 || sub.Min.Y&mask != 0 || sub.Max.X&mask != 0 || sub.Max.Y&mask != 0 {
		return false
	}
	covW := sizeForLevel(parentW, level) << level
	covH := sizeForLevel(parentH, level) << level
	return sub.Min.X >= 0 && sub.Min.Y >= 0 && sub.Max.X <= covW && sub.Max.Y <= covH
}

// maxAlignedMipmapLevel returns the highest level in [0, min(requestedLevel, maxMipmapLevel)]
// for which sub satisfies the 2^L grid alignment invariant.
func maxAlignedMipmapLevel(sub image.Rectangle, parentW, parentH, requestedLevel int) int {
	for level := min(requestedLevel, maxMipmapLevel); level > 0; level-- {
		if isSubImageAlignedForMipLevel(sub, parentW, parentH, level) {
			return level
		}
	}
	return 0
}

func cpuAdjustRepeat(p, origin, size float64) float64 {
	d := p - origin
	return d - size*math.Floor(d/size) + origin
}

// cpuSampleAt mirrors WGSL src0_at(pos): returns normalized RGBA in [0,1] inside [origin, origin+size),
// or transparent black outside.
func cpuSampleAt(img *cpuRGBAImage, posX, posY, originX, originY, sizeX, sizeY float64) [4]float64 {
	if posX < originX || posX >= originX+sizeX || posY < originY || posY >= originY+sizeY {
		return [4]float64{}
	}
	ix := int(math.Floor(posX))
	iy := int(math.Floor(posY))
	if ix < 0 {
		ix = 0
	} else if ix >= img.width {
		ix = img.width - 1
	}
	if iy < 0 {
		iy = 0
	} else if iy >= img.height {
		iy = img.height - 1
	}
	c := img.at(ix, iy)
	return [4]float64{
		float64(c[0]) / 255.0,
		float64(c[1]) / 255.0,
		float64(c[2]) / 255.0,
		float64(c[3]) / 255.0,
	}
}

// cpuSampleLinear mirrors builtinshader FilterLinear with AddressClampToZero or AddressRepeat.
func cpuSampleLinear(img *cpuRGBAImage, srcX, srcY float64, region image.Rectangle, addr builtinshader.Address) [4]byte {
	originX := float64(region.Min.X)
	originY := float64(region.Min.Y)
	sizeX := float64(region.Dx())
	sizeY := float64(region.Dy())

	p0x := srcX - 0.5
	p0y := srcY - 0.5
	p1x := srcX + 0.5
	p1y := srcY + 0.5

	if addr == builtinshader.AddressRepeat {
		p0x = cpuAdjustRepeat(p0x, originX, sizeX)
		p0y = cpuAdjustRepeat(p0y, originY, sizeY)
		p1x = cpuAdjustRepeat(p1x, originX, sizeX)
		p1y = cpuAdjustRepeat(p1y, originY, sizeY)
	}

	c0 := cpuSampleAt(img, p0x, p0y, originX, originY, sizeX, sizeY)
	c1 := cpuSampleAt(img, p1x, p0y, originX, originY, sizeX, sizeY)
	c2 := cpuSampleAt(img, p0x, p1y, originX, originY, sizeX, sizeY)
	c3 := cpuSampleAt(img, p1x, p1y, originX, originY, sizeX, sizeY)

	rateX := p1x - math.Floor(p1x)
	rateY := p1y - math.Floor(p1y)

	var out [4]byte
	for ch := range 4 {
		top := c0[ch]*(1-rateX) + c1[ch]*rateX
		bot := c2[ch]*(1-rateX) + c3[ch]*rateX
		val := top*(1-rateY) + bot*rateY
		if val < 0 {
			val = 0
		} else if val > 1 {
			val = 1
		}
		out[ch] = uint8(math.Round(val * 255.0))
	}
	return out
}

// cpuRenderShrunkQuad renders the expected RGBA8 output of drawing sub (optionally tiled
// srcRepeatCols x srcRepeatRows times, extended outward by srcOverscan, and shifted by srcEps)
// onto a dstW x dstH target sampling from chain[level] with the given address mode.
func cpuRenderShrunkQuad(chain []*cpuRGBAImage, level int, sub image.Rectangle, dstW, dstH int, srcRepeatCols, srcRepeatRows int, srcOverscanX, srcOverscanY, srcEpsX, srcEpsY float64, addr builtinshader.Address) *cpuRGBAImage {
	out := newCPURGBAImage(dstW, dstH)
	lvlImg := chain[level]
	scaledRegion := image.Rect(sub.Min.X>>level, sub.Min.Y>>level, sub.Max.X>>level, sub.Max.Y>>level)
	scale := float64(int(1) << level)

	if srcRepeatCols <= 0 {
		srcRepeatCols = 1
	}
	if srcRepeatRows <= 0 {
		srcRepeatRows = 1
	}

	sx0 := float64(sub.Min.X) - srcOverscanX + srcEpsX
	sy0 := float64(sub.Min.Y) - srcOverscanY + srcEpsY
	sx1 := float64(sub.Min.X+sub.Dx()*srcRepeatCols) + srcOverscanX + srcEpsX
	sy1 := float64(sub.Min.Y+sub.Dy()*srcRepeatRows) + srcOverscanY + srcEpsY
	sw := sx1 - sx0
	sh := sy1 - sy0

	for dy := range dstH {
		v := (float64(dy) + 0.5) / float64(dstH)
		sy := (sy0 + v*sh) / scale
		for dx := range dstW {
			u := (float64(dx) + 0.5) / float64(dstW)
			sx := (sx0 + u*sw) / scale
			out.set(dx, dy, cpuSampleLinear(lvlImg, sx, sy, scaledRegion, addr))
		}
	}
	return out
}

// cpuQuadBoundaryCrossings reports whether any pixel center sampled by the shrunk quad
// has bilinear taps crossing below scaledRegion.Min (p0 < Min) and/or at or above
// scaledRegion.Max (p1 >= Max).
func cpuQuadBoundaryCrossings(level int, sub image.Rectangle, dstW, dstH, srcRepeatCols, srcRepeatRows int, srcOverscanX, srcOverscanY, srcEpsX, srcEpsY float64) (crossedMin, crossedMax bool) {
	scaledRegion := image.Rect(sub.Min.X>>level, sub.Min.Y>>level, sub.Max.X>>level, sub.Max.Y>>level)
	scale := float64(int(1) << level)

	if srcRepeatCols <= 0 {
		srcRepeatCols = 1
	}
	if srcRepeatRows <= 0 {
		srcRepeatRows = 1
	}

	sx0 := float64(sub.Min.X) - srcOverscanX + srcEpsX
	sy0 := float64(sub.Min.Y) - srcOverscanY + srcEpsY
	sx1 := float64(sub.Min.X+sub.Dx()*srcRepeatCols) + srcOverscanX + srcEpsX
	sy1 := float64(sub.Min.Y+sub.Dy()*srcRepeatRows) + srcOverscanY + srcEpsY
	sw := sx1 - sx0
	sh := sy1 - sy0

	minX := float64(scaledRegion.Min.X)
	minY := float64(scaledRegion.Min.Y)
	maxX := float64(scaledRegion.Max.X)
	maxY := float64(scaledRegion.Max.Y)

	for dy := range dstH {
		v := (float64(dy) + 0.5) / float64(dstH)
		sy := (sy0 + v*sh) / scale
		p0y := sy - 0.5
		p1y := sy + 0.5
		for dx := range dstW {
			u := (float64(dx) + 0.5) / float64(dstW)
			sx := (sx0 + u*sw) / scale
			p0x := sx - 0.5
			p1x := sx + 0.5
			if p0x < minX || p0y < minY {
				crossedMin = true
			}
			if p1x >= maxX || p1y >= maxY {
				crossedMax = true
			}
			if crossedMin && crossedMax {
				return true, true
			}
		}
	}
	return crossedMin, crossedMax
}

type mipmapSubImageCase struct {
	parentW, parentH int
	sub              image.Rectangle
	dstW, dstH       int
	addr             builtinshader.Address
	srcRepeatCols    int
	srcRepeatRows    int
	srcEpsX, srcEpsY float32
	// srcOverscanX/Y extend the level-0 source UV range outward on both sides of sub
	// so bilinear taps genuinely cross p0 < scaledRegion.Min and p1 >= scaledRegion.Max.
	srcOverscanX, srcOverscanY float32
	seed                       uint64
	// checkOracle enables per-pixel comparison against cpuRenderShrunkQuad.
	checkOracle    bool
	maxChannelDiff int
	// requireMipLevel > 0 asserts that mipmapLevelFor actually requests at least this level.
	requireMipLevel int
	// requireBoundaryCross asserts that sampling crosses scaledRegion bounds and that
	// AddressClampToZero and AddressRepeat produce distinct CPU oracle outputs.
	requireBoundaryCross bool
	// requireBothBoundsCross additionally asserts that both p0 < scaledRegion.Min and
	// p1 >= scaledRegion.Max are exercised in the same draw.
	requireBothBoundsCross bool
}

// verifyMipmapSubImageNoBleed renders a shrunk sub-image whose parent is surrounded by
// mipmapSentinelColor through the real render.Image pipeline and checks:
//  1. Zero sentinel channel bleed (R == 0 and B == 0 for every output pixel).
//  2. Non-empty interior signal (guards against collapsed/empty scaled regions).
//  3. Optional pixel-level agreement with the pure-CPU floor(w/2) box-filter oracle.
func verifyMipmapSubImageNoBleed(t *testing.T, tc mipmapSubImageCase) {
	t.Helper()

	if tc.parentW <= 0 || tc.parentH <= 0 || tc.dstW <= 0 || tc.dstH <= 0 || tc.sub.Empty() {
		t.Fatalf("invalid test case dimensions: %+v", tc)
	}
	if !tc.sub.In(image.Rect(0, 0, tc.parentW, tc.parentH)) {
		t.Fatalf("sub-image %v not inside parent %dx%d", tc.sub, tc.parentW, tc.parentH)
	}

	cpuBase := newCPURGBAImage(tc.parentW, tc.parentH)
	cpuBase.fillSentinelAndSubImage(tc.sub, tc.seed)

	src := NewImage(tc.parentW, tc.parentH, atlas.ImageTypeRegular)
	defer src.Deallocate()
	src.WritePixels(cpuBase.pixels, image.Rect(0, 0, tc.parentW, tc.parentH))

	dst := NewImage(tc.dstW, tc.dstH, atlas.ImageTypeRegular)
	defer dst.Deallocate()

	repCols := max(tc.srcRepeatCols, 1)
	repRows := max(tc.srcRepeatRows, 1)
	sx0 := float32(tc.sub.Min.X) - tc.srcOverscanX + tc.srcEpsX
	sy0 := float32(tc.sub.Min.Y) - tc.srcOverscanY + tc.srcEpsY
	sx1 := float32(tc.sub.Min.X+tc.sub.Dx()*repCols) + tc.srcOverscanX + tc.srcEpsX
	sy1 := float32(tc.sub.Min.Y+tc.sub.Dy()*repRows) + tc.srcOverscanY + tc.srcEpsY
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(
		vs[:],
		0, 0, float32(tc.dstW), float32(tc.dstH),
		sx0, sy0, sx1, sy1,
		1, 1, 1, 1,
	)

	reqLevel := mipmapLevelFor(vs[:], graphics.QuadIndices())
	if tc.requireMipLevel > 0 && reqLevel < tc.requireMipLevel {
		t.Fatalf("mipmapLevelFor = %d, want >= %d (sub=%v dst=%dx%d)", reqLevel, tc.requireMipLevel, tc.sub, tc.dstW, tc.dstH)
	}

	var sh *atlas.Shader
	switch tc.addr {
	case builtinshader.AddressClampToZero:
		sh = linearClampToZeroShader()
	case builtinshader.AddressRepeat:
		sh = linearRepeatShader()
	default:
		t.Fatalf("unsupported address mode %v", tc.addr)
	}

	dr := image.Rect(0, 0, tc.dstW, tc.dstH)
	sr := [graphics.ShaderSrcImageCount]image.Rectangle{tc.sub}
	dst.DrawTriangles(
		[graphics.ShaderSrcImageCount]*Image{src},
		vs[:],
		graphics.QuadIndices(),
		graphicsdriver.BlendCopy,
		graphicsdriver.RenderState{},
		dr,
		sr,
		sh,
		nil,
		false,
	)

	got := make([]byte, 4*tc.dstW*tc.dstH)
	dst.ReadPixels(got, dr)
	if err := drainError(); err != nil {
		t.Fatalf("ReadPixels recorded error: %v", err)
	}

	// (a) Sentinel leakage must be strictly zero.
	if leaked, lx, ly, px := detectSentinelBleed(got, tc.dstW, tc.dstH); leaked {
		t.Fatalf("sentinel color leaked at dst(%d,%d) = RGBA%v (parent=%dx%d sub=%v dst=%dx%d reqLevel=%d addr=%v eps=(%g,%g))",
			lx, ly, px, tc.parentW, tc.parentH, tc.sub, tc.dstW, tc.dstH, reqLevel, tc.addr, tc.srcEpsX, tc.srcEpsY)
	}

	// Verify at least one pixel has non-zero green & alpha (prevents silent collapse to empty region).
	var hasSignal bool
	for i := 0; i < len(got); i += 4 {
		if got[i+1] > 0 && got[i+3] > 0 {
			hasSignal = true
			break
		}
	}
	if !hasSignal {
		t.Fatalf("rendered output is completely empty/transparent (parent=%dx%d sub=%v dst=%dx%d reqLevel=%d addr=%v)",
			tc.parentW, tc.parentH, tc.sub, tc.dstW, tc.dstH, reqLevel, tc.addr)
	}

	// (b) Differential comparison against pure-CPU floor(w/2) box-filter oracle.
	if !tc.checkOracle {
		return
	}

	expectedLevel := maxAlignedMipmapLevel(tc.sub, tc.parentW, tc.parentH, reqLevel)
	chain := buildRenderCPUMipmapChain(cpuBase, expectedLevel)
	want := cpuRenderShrunkQuad(chain, expectedLevel, tc.sub, tc.dstW, tc.dstH, repCols, repRows, float64(tc.srcOverscanX), float64(tc.srcOverscanY), float64(tc.srcEpsX), float64(tc.srcEpsY), tc.addr)

	if tc.requireBoundaryCross || tc.requireBothBoundsCross {
		crossedMin, crossedMax := cpuQuadBoundaryCrossings(expectedLevel, tc.sub, tc.dstW, tc.dstH, repCols, repRows, float64(tc.srcOverscanX), float64(tc.srcOverscanY), float64(tc.srcEpsX), float64(tc.srcEpsY))
		if tc.requireBothBoundsCross && (!crossedMin || !crossedMax) {
			t.Fatalf("expected sampling across both scaledRegion.Min and scaledRegion.Max, got crossedMin=%v crossedMax=%v (level=%d sub=%v dst=%dx%d overscan=(%g,%g) eps=(%g,%g))",
				crossedMin, crossedMax, expectedLevel, tc.sub, tc.dstW, tc.dstH, tc.srcOverscanX, tc.srcOverscanY, tc.srcEpsX, tc.srcEpsY)
		}
		if tc.requireBoundaryCross && !crossedMin && !crossedMax {
			t.Fatalf("expected boundary crossing sampling outside scaledRegion, got none (level=%d sub=%v dst=%dx%d overscan=(%g,%g) eps=(%g,%g))",
				expectedLevel, tc.sub, tc.dstW, tc.dstH, tc.srcOverscanX, tc.srcOverscanY, tc.srcEpsX, tc.srcEpsY)
		}
		otherAddr := builtinshader.AddressRepeat
		if tc.addr == builtinshader.AddressRepeat {
			otherAddr = builtinshader.AddressClampToZero
		}
		other := cpuRenderShrunkQuad(chain, expectedLevel, tc.sub, tc.dstW, tc.dstH, repCols, repRows, float64(tc.srcOverscanX), float64(tc.srcOverscanY), float64(tc.srcEpsX), float64(tc.srcEpsY), otherAddr)
		if bytes.Equal(want.pixels, other.pixels) {
			t.Fatalf("boundary case did not differentiate AddressClampToZero from AddressRepeat (level=%d sub=%v dst=%dx%d overscan=(%g,%g) eps=(%g,%g))",
				expectedLevel, tc.sub, tc.dstW, tc.dstH, tc.srcOverscanX, tc.srcOverscanY, tc.srcEpsX, tc.srcEpsY)
		}
	}

	tol := tc.maxChannelDiff
	if tol <= 0 {
		// Each mip level + final draw rounds to RGBA8; allow 2 + expectedLevel LSBs.
		tol = expectedLevel + 2
	}
	for y := range tc.dstH {
		for x := range tc.dstW {
			off := 4 * (y*tc.dstW + x)
			gpx := [4]byte{got[off], got[off+1], got[off+2], got[off+3]}
			wpx := want.at(x, y)
			for ch := range 4 {
				diff := int(gpx[ch]) - int(wpx[ch])
				if diff < 0 {
					diff = -diff
				}
				if diff > tol {
					t.Fatalf("CPU oracle mismatch at dst(%d,%d) ch=%d: got RGBA%v, want RGBA%v (diff=%d > tol=%d; parent=%dx%d sub=%v dst=%dx%d level=%d addr=%v eps=(%g,%g))",
						x, y, ch, gpx, wpx, diff, tol, tc.parentW, tc.parentH, tc.sub, tc.dstW, tc.dstH, expectedLevel, tc.addr, tc.srcEpsX, tc.srcEpsY)
				}
			}
		}
	}
}

// TestMipmapCPUOracleSelfCheck validates the pure-CPU floor(w/2) box-filter chain,
// sentinel bleed detector, 2^L alignment predicate, and boundary linear sampler.
func TestMipmapCPUOracleSelfCheck(t *testing.T) {
	// 1. Exact 2x2 box-filter chain on an odd 5x5 parent: level 1 is 2x2, level 2 is 1x1.
	base := newCPURGBAImage(5, 5)
	for y := range 5 {
		for x := range 5 {
			base.set(x, y, [4]byte{0, byte((y*5 + x) * 10), 0, 255})
		}
	}
	chain := buildCPUMipmapChain(base, 4)
	if len(chain) != 3 {
		t.Fatalf("5x5 mip chain len = %d, want 3 (5x5, 2x2, 1x1)", len(chain))
	}
	if chain[1].width != 2 || chain[1].height != 2 {
		t.Fatalf("level 1 size = %dx%d, want 2x2", chain[1].width, chain[1].height)
	}
	if chain[2].width != 1 || chain[2].height != 1 {
		t.Fatalf("level 2 size = %dx%d, want 1x1", chain[2].width, chain[2].height)
	}
	// (0,0) at level 1 averages (0,0)=0, (1,0)=10, (0,1)=50, (1,1)=60 -> 30.
	if got := chain[1].at(0, 0); got != ([4]byte{0, 30, 0, 255}) {
		t.Errorf("level 1 (0,0) = %v, want [0 30 0 255]", got)
	}
	// (1,1) at level 1 averages (2,2)=120, (3,2)=130, (2,3)=170, (3,3)=180 -> 150.
	if got := chain[1].at(1, 1); got != ([4]byte{0, 150, 0, 255}) {
		t.Errorf("level 1 (1,1) = %v, want [0 150 0 255]", got)
	}

	// 2. Sentinel bleed detection on unaligned vs aligned sub-images in the CPU box chain.
	unalignedBase := newCPURGBAImage(5, 5)
	unalignedBase.fillSentinelAndSubImage(image.Rect(1, 1, 4, 4), 1)
	unalignedChain := buildCPUMipmapChain(unalignedBase, 2)
	scaledUnaligned := scaleMipmapRegion(image.Rect(1, 1, 4, 4), 1, sizeForLevel(5, 1), sizeForLevel(5, 1))
	if leaked, _, _ := cpuMipLevelHasSentinelBleed(unalignedChain, 1, scaledUnaligned); !leaked {
		t.Errorf("expected CPU oracle to detect sentinel bleed for unaligned [1,4)x[1,4) in 5x5 at level 1")
	}

	alignedBase := newCPURGBAImage(16, 16)
	alignedBase.fillSentinelAndSubImage(image.Rect(4, 4, 12, 12), 2)
	alignedChain := buildCPUMipmapChain(alignedBase, 3)
	for lvl := 1; lvl <= 2; lvl++ {
		sr := scaleMipmapRegion(image.Rect(4, 4, 12, 12), lvl, sizeForLevel(16, lvl), sizeForLevel(16, lvl))
		if leaked, pt, px := cpuMipLevelHasSentinelBleed(alignedChain, lvl, sr); leaked {
			t.Errorf("unexpected CPU sentinel bleed for aligned [4,12)x[4,12) at level %d pt=%v px=%v", lvl, pt, px)
		}
	}

	// 3. 2^L alignment predicate edge cases from §2.1(3).
	alignCases := []struct {
		name             string
		parentW, parentH int
		sub              image.Rectangle
		reqLevel         int
		wantLevel        int
	}{
		{"odd w=5 tail [4,5)", 5, 5, image.Rect(4, 0, 5, 4), 1, 0},
		{"odd w=5 unaligned [1,4)", 5, 5, image.Rect(1, 1, 4, 4), 2, 0},
		{"odd w=5 aligned prefix [0,4)", 5, 5, image.Rect(0, 0, 4, 4), 2, 2},
		{"odd w=7 tail [5,7)", 7, 7, image.Rect(5, 5, 7, 7), 1, 0},
		{"odd w=7 aligned [2,6) at L=1 only", 7, 7, image.Rect(2, 2, 6, 6), 2, 1},
		{"even w=32 [2,18) caps at L=1", 32, 32, image.Rect(2, 2, 18, 18), 3, 1},
		{"even w=64 [16,48) allows L=4", 64, 64, image.Rect(16, 16, 48, 48), 4, 4},
		{"empty rect sentinel preserved", 16, 16, image.Rectangle{}, 3, 3},
	}
	for _, tc := range alignCases {
		if got := maxAlignedMipmapLevel(tc.sub, tc.parentW, tc.parentH, tc.reqLevel); got != tc.wantLevel {
			t.Errorf("%s: maxAlignedMipmapLevel = %d, want %d", tc.name, got, tc.wantLevel)
		}
	}
}

// TestMipmapSubImageAligned verifies that 2^L-aligned sub-images shrunk across mipmap
// levels 1..4 with AddressClampToZero and AddressRepeat (including ±ε boundary offsets)
// have zero sentinel leakage and match the pure-CPU floor(w/2) box-filter oracle.
func TestMipmapSubImageAligned(t *testing.T) {
	cases := []struct {
		name string
		tc   mipmapSubImageCase
	}{
		{
			name: "L1_clamp_interior_32x32",
			tc: mipmapSubImageCase{
				parentW: 32, parentH: 32,
				sub: image.Rect(6, 4, 26, 24), dstW: 8, dstH: 8,
				addr: builtinshader.AddressClampToZero, seed: 11,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "L1_repeat_interior_32x32",
			tc: mipmapSubImageCase{
				parentW: 32, parentH: 32,
				sub: image.Rect(6, 4, 26, 24), dstW: 8, dstH: 8,
				addr: builtinshader.AddressRepeat, seed: 12,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "L2_clamp_64x64",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 8, 48, 40), dstW: 6, dstH: 6,
				addr: builtinshader.AddressClampToZero, seed: 21,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "L2_repeat_64x64",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 8, 48, 40), dstW: 6, dstH: 6,
				addr: builtinshader.AddressRepeat, seed: 22,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "L2_nonsquare_96x48",
			tc: mipmapSubImageCase{
				parentW: 96, parentH: 48,
				sub: image.Rect(16, 12, 80, 44), dstW: 12, dstH: 6,
				addr: builtinshader.AddressClampToZero, seed: 23,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "L3_clamp_128x128",
			tc: mipmapSubImageCase{
				parentW: 128, parentH: 128,
				sub: image.Rect(32, 16, 96, 80), dstW: 6, dstH: 6,
				addr: builtinshader.AddressClampToZero, seed: 31,
				checkOracle: true, requireMipLevel: 3,
			},
		},
		{
			name: "L3_repeat_128x128",
			tc: mipmapSubImageCase{
				parentW: 128, parentH: 128,
				sub: image.Rect(32, 16, 96, 80), dstW: 6, dstH: 6,
				addr: builtinshader.AddressRepeat, seed: 32,
				checkOracle: true, requireMipLevel: 3,
			},
		},
		{
			name: "L4_clamp_256x256",
			tc: mipmapSubImageCase{
				parentW: 256, parentH: 256,
				sub: image.Rect(64, 32, 192, 160), dstW: 6, dstH: 6,
				addr: builtinshader.AddressClampToZero, seed: 41,
				checkOracle: true, requireMipLevel: 4,
			},
		},
		{
			name: "L2_clamp_boundary_plus_eps",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 16, 48, 48), dstW: 6, dstH: 6,
				addr:         builtinshader.AddressClampToZero,
				srcOverscanX: 2.0, srcOverscanY: 2.0,
				srcEpsX: 0.25, srcEpsY: 0.25, seed: 51,
				checkOracle: true, requireMipLevel: 2,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L2_clamp_boundary_minus_eps",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 16, 48, 48), dstW: 6, dstH: 6,
				addr:         builtinshader.AddressClampToZero,
				srcOverscanX: 2.0, srcOverscanY: 2.0,
				srcEpsX: -0.25, srcEpsY: -0.25, seed: 52,
				checkOracle: true, requireMipLevel: 2,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L2_repeat_boundary_plus_eps",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 16, 48, 48), dstW: 12, dstH: 12,
				srcRepeatCols: 2, srcRepeatRows: 2,
				addr:         builtinshader.AddressRepeat,
				srcOverscanX: 2.0, srcOverscanY: 2.0,
				srcEpsX: 0.25, srcEpsY: -0.25, seed: 53,
				checkOracle: true, requireMipLevel: 2,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L3_clamp_boundary_overscan",
			tc: mipmapSubImageCase{
				parentW: 128, parentH: 128,
				sub: image.Rect(32, 16, 96, 80), dstW: 7, dstH: 7,
				addr:         builtinshader.AddressClampToZero,
				srcOverscanX: 5.0, srcOverscanY: 5.0,
				srcEpsX: 0.5, srcEpsY: -0.5, seed: 54,
				checkOracle: true, requireMipLevel: 3,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L4_repeat_boundary_overscan",
			tc: mipmapSubImageCase{
				parentW: 256, parentH: 256,
				sub: image.Rect(64, 32, 192, 160), dstW: 7, dstH: 7,
				addr:         builtinshader.AddressRepeat,
				srcOverscanX: 10.0, srcOverscanY: 10.0,
				srcEpsX: -1.0, srcEpsY: 1.0, seed: 55,
				checkOracle: true, requireMipLevel: 4,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		// Odd-sized parents (parentW = cellsW*(1<<L) + oddTail) with 2^L-grid-aligned
		// sub-images abutting the odd sentinel tail; these pass immediately in Wave 0.
		{
			name: "L1_odd_parent_35x29_clamp",
			tc: mipmapSubImageCase{
				parentW: 35, parentH: 29, // 17*2 + 1, 14*2 + 1
				sub: image.Rect(4, 2, 34, 28), dstW: 10, dstH: 8,
				addr:         builtinshader.AddressClampToZero,
				srcOverscanX: 1.25, srcOverscanY: 1.25, seed: 61,
				checkOracle: true, requireMipLevel: 1,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L2_odd_parent_51x43_repeat",
			tc: mipmapSubImageCase{
				parentW: 51, parentH: 43, // 12*4 + 3, 10*4 + 3
				sub: image.Rect(8, 4, 48, 40), dstW: 12, dstH: 10,
				srcRepeatCols: 2, srcRepeatRows: 2,
				addr:         builtinshader.AddressRepeat,
				srcOverscanX: 2.25, srcOverscanY: 2.25, seed: 62,
				checkOracle: true, requireMipLevel: 2,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L3_odd_parent_101x85_clamp",
			tc: mipmapSubImageCase{
				parentW: 101, parentH: 85, // 12*8 + 5, 10*8 + 5
				sub: image.Rect(16, 8, 96, 80), dstW: 7, dstH: 6,
				addr:         builtinshader.AddressClampToZero,
				srcOverscanX: 4.5, srcOverscanY: 4.5, seed: 63,
				checkOracle: true, requireMipLevel: 3,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
		{
			name: "L4_odd_parent_139x123_repeat",
			tc: mipmapSubImageCase{
				parentW: 139, parentH: 123, // 8*16 + 11, 7*16 + 11
				sub: image.Rect(16, 16, 128, 112), dstW: 5, dstH: 4,
				addr:         builtinshader.AddressRepeat,
				srcOverscanX: 8.5, srcOverscanY: 8.5, seed: 64,
				checkOracle: true, requireMipLevel: 4,
				requireBoundaryCross: true, requireBothBoundsCross: true,
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			verifyMipmapSubImageNoBleed(t, c.tc)
		})
	}
}

// TestMipmapSubImageUnalignedAndOddParent exercises the odd-sized parent and unaligned
// sub-image boundary cases from §2.1(3) and §4.1.1, verifying that the 2^L grid alignment
// clamp prevents sentinel bleeding and matches the CPU reference oracle.
func TestMipmapSubImageUnalignedAndOddParent(t *testing.T) {
	cases := []struct {
		name string
		tc   mipmapSubImageCase
	}{
		{
			name: "odd_w5_tail_[4,5)",
			tc: mipmapSubImageCase{
				parentW: 5, parentH: 5,
				sub: image.Rect(4, 0, 5, 5), dstW: 1, dstH: 1,
				srcRepeatCols: 4, srcRepeatRows: 1,
				addr: builtinshader.AddressRepeat, seed: 101,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "odd_w5_unaligned_[1,4)",
			tc: mipmapSubImageCase{
				parentW: 5, parentH: 5,
				sub: image.Rect(1, 1, 4, 4), dstW: 1, dstH: 1,
				addr: builtinshader.AddressClampToZero, seed: 102,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "odd_w7_unaligned_[5,7)",
			tc: mipmapSubImageCase{
				parentW: 7, parentH: 7,
				sub: image.Rect(5, 5, 7, 7), dstW: 1, dstH: 1,
				srcRepeatCols: 2, srcRepeatRows: 2,
				addr: builtinshader.AddressRepeat, seed: 103,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "odd_w7_unaligned_repeat_[1,6)",
			tc: mipmapSubImageCase{
				parentW: 7, parentH: 7,
				sub: image.Rect(1, 1, 6, 6), dstW: 2, dstH: 2,
				addr: builtinshader.AddressRepeat, seed: 104,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "even_w16_odd_offset_[1,9)",
			tc: mipmapSubImageCase{
				parentW: 16, parentH: 16,
				sub: image.Rect(1, 1, 9, 9), dstW: 3, dstH: 3,
				addr: builtinshader.AddressClampToZero, seed: 105,
				checkOracle: true, requireMipLevel: 1,
			},
		},
		{
			name: "even_w32_partial_align_[2,18)_to_3x3",
			tc: mipmapSubImageCase{
				parentW: 32, parentH: 32,
				sub: image.Rect(2, 2, 18, 18), dstW: 3, dstH: 3,
				addr: builtinshader.AddressClampToZero, seed: 106,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "float32_eps_bumps_level2_to_unaligned_level3",
			tc: mipmapSubImageCase{
				parentW: 52, parentH: 24,
				sub: image.Rect(12, 16, 20, 24), dstW: 1, dstH: 1,
				addr: builtinshader.AddressRepeat, srcEpsX: -0.001, srcEpsY: -0.001, seed: 107,
				checkOracle: true, requireMipLevel: 3,
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			verifyMipmapSubImageNoBleed(t, c.tc)
		})
	}
}

// FuzzMipmapSubImage fuzzes both 2^L-aligned sub-images (L=1..4 with overscan/±ε boundary
// crossings on even and odd-tailed parents) and arbitrary unaligned / odd-tail sub-images
// surrounded by sentinel magenta, verifying zero sentinel leakage and CPU oracle agreement.
func FuzzMipmapSubImage(f *testing.F) {
	// Seeds: mode (even=aligned, odd=unaligned), p1, p2, p3, p4, p5, p6, dstMode, addrMode, epsMode, tailW, tailH, seed
	// Aligned L=1..4 seeds:
	f.Add(uint8(0), uint8(8), uint8(8), uint8(1), uint8(1), uint8(6), uint8(6), uint8(0), uint8(0), int8(0), uint8(0), uint8(0), uint64(1))
	f.Add(uint8(0), uint8(10), uint8(6), uint8(2), uint8(1), uint8(6), uint8(4), uint8(1), uint8(1), int8(1), uint8(1), uint8(1), uint64(2))
	f.Add(uint8(2), uint8(8), uint8(8), uint8(2), uint8(1), uint8(4), uint8(6), uint8(0), uint8(0), int8(-1), uint8(3), uint8(1), uint64(3))
	f.Add(uint8(2), uint8(12), uint8(10), uint8(3), uint8(2), uint8(6), uint8(5), uint8(2), uint8(3), int8(2), uint8(2), uint8(3), uint64(4))
	f.Add(uint8(4), uint8(8), uint8(8), uint8(1), uint8(2), uint8(6), uint8(4), uint8(0), uint8(0), int8(-2), uint8(5), uint8(3), uint64(5))
	f.Add(uint8(4), uint8(8), uint8(8), uint8(2), uint8(2), uint8(6), uint8(6), uint8(1), uint8(2), int8(1), uint8(7), uint8(5), uint64(6))
	f.Add(uint8(6), uint8(8), uint8(8), uint8(2), uint8(1), uint8(4), uint8(6), uint8(0), uint8(1), int8(1), uint8(11), uint8(9), uint64(7))
	f.Add(uint8(6), uint8(8), uint8(8), uint8(1), uint8(1), uint8(7), uint8(7), uint8(2), uint8(3), int8(-1), uint8(15), uint8(13), uint64(8))
	// Unaligned & odd-parent seeds:
	f.Add(uint8(1), uint8(5), uint8(5), uint8(4), uint8(0), uint8(1), uint8(5), uint8(0), uint8(3), int8(0), uint8(0), uint8(0), uint64(101))
	f.Add(uint8(1), uint8(5), uint8(5), uint8(1), uint8(1), uint8(3), uint8(3), uint8(0), uint8(0), int8(0), uint8(0), uint8(0), uint64(102))
	f.Add(uint8(1), uint8(7), uint8(7), uint8(5), uint8(5), uint8(2), uint8(2), uint8(0), uint8(7), int8(1), uint8(0), uint8(0), uint64(103))
	f.Add(uint8(1), uint8(7), uint8(7), uint8(1), uint8(1), uint8(5), uint8(5), uint8(1), uint8(1), int8(-1), uint8(0), uint8(0), uint64(104))
	f.Add(uint8(1), uint8(32), uint8(32), uint8(2), uint8(2), uint8(16), uint8(16), uint8(2), uint8(0), int8(0), uint8(0), uint8(0), uint64(105))
	f.Add(uint8(1), uint8(52), uint8(24), uint8(12), uint8(16), uint8(8), uint8(8), uint8(0), uint8(1), int8(-2), uint8(0), uint8(0), uint64(106))
	f.Add(uint8(1), uint8(63), uint8(47), uint8(3), uint8(5), uint8(37), uint8(29), uint8(3), uint8(5), int8(2), uint8(0), uint8(0), uint64(107))

	f.Fuzz(func(t *testing.T, mode, p1, p2, p3, p4, p5, p6, dstMode, addrMode uint8, epsMode int8, oddTailW, oddTailH uint8, seed uint64) {
		addr := builtinshader.AddressClampToZero
		if addrMode&1 == 1 {
			addr = builtinshader.AddressRepeat
		}
		repCols := 1 + int((addrMode>>1)&1)
		repRows := 1 + int((addrMode>>2)&1)

		if mode&1 == 0 {
			// Mode 0: 2^L-aligned sub-image on even or odd-tailed parent (L in [1, 4]).
			level := 1 + int((mode>>1)%4)
			unit := 1 << level

			maxCells := max(256/unit, 4)
			cellsW := 3 + int(p1)%max(maxCells-2, 1)
			cellsH := 3 + int(p2)%max(maxCells-2, 1)

			minCellX := int(p3) % max(cellsW-2, 1)
			minCellY := int(p4) % max(cellsH-2, 1)
			remW := cellsW - minCellX
			remH := cellsH - minCellY
			subCellsW := 3 + int(p5)%max(remW-2, 1)
			subCellsH := 3 + int(p6)%max(remH-2, 1)

			tailW := int(oddTailW) % unit
			tailH := int(oddTailH) % unit
			parentW := cellsW*unit + tailW
			parentH := cellsH*unit + tailH
			sub := image.Rect(
				minCellX*unit,
				minCellY*unit,
				(minCellX+subCellsW)*unit,
				(minCellY+subCellsH)*unit,
			)

			u := float32(unit)
			var overscanX, overscanY, epsX, epsY float32
			var reqBoundary, reqBothBounds bool
			switch epsMode % 5 {
			case 1:
				overscanX, overscanY = 0.65*u, 0.65*u
				epsX, epsY = 0.05*u, 0.05*u
				reqBoundary, reqBothBounds = true, true
			case -1:
				overscanX, overscanY = 0.65*u, 0.65*u
				epsX, epsY = -0.05*u, -0.05*u
				reqBoundary, reqBothBounds = true, true
			case 2:
				epsX, epsY = 0.60*u, -0.60*u
				reqBoundary, reqBothBounds = true, true
			case -2:
				epsX, epsY = -0.60*u, 0.60*u
				reqBoundary, reqBothBounds = true, true
			}
			if repCols > 1 || repRows > 1 {
				reqBoundary = true
			}

			effCellsW := float64(subCellsW*repCols) + 2.0*float64(overscanX)/float64(unit)
			effCellsH := float64(subCellsH*repRows) + 2.0*float64(overscanY)/float64(unit)
			loW := int(math.Floor(effCellsW/2.0)) + 1
			hiW := int(math.Ceil(effCellsW)) - 1
			loH := int(math.Floor(effCellsH/2.0)) + 1
			hiH := int(math.Ceil(effCellsH)) - 1
			dstW := loW + int(dstMode)%(hiW-loW+1)
			dstH := loH + int(dstMode>>2)%(hiH-loH+1)

			verifyMipmapSubImageNoBleed(t, mipmapSubImageCase{
				parentW:                parentW,
				parentH:                parentH,
				sub:                    sub,
				dstW:                   dstW,
				dstH:                   dstH,
				addr:                   addr,
				srcRepeatCols:          repCols,
				srcRepeatRows:          repRows,
				srcOverscanX:           overscanX,
				srcOverscanY:           overscanY,
				srcEpsX:                epsX,
				srcEpsY:                epsY,
				seed:                   seed,
				checkOracle:            true,
				requireMipLevel:        level,
				requireBoundaryCross:   reqBoundary,
				requireBothBoundsCross: reqBothBounds,
			})
			return
		}

		// Mode 1: Arbitrary unaligned / odd-parent strict sub-image surrounded by sentinel magenta.
		if addr == builtinshader.AddressClampToZero {
			// For ClampToZero, do not tile outside sub; pick a strict sub-image at least 3x3
			// so shrinking to dst >= 1x1 requests mipmap level >= 1 while sampling inside sub.
			repCols, repRows = 1, 1
			parentW := 4 + int(p1)%93 // [4, 96]
			parentH := 4 + int(p2)%93 // [4, 96]

			minX := int(p3) % (parentW - 2)
			minY := int(p4) % (parentH - 2)
			subW := 3 + int(p5)%(parentW-minX-2)
			subH := 3 + int(p6)%(parentH-minY-2)
			sub := image.Rect(minX, minY, minX+subW, minY+subH)
			if sub == image.Rect(0, 0, parentW, parentH) {
				sub.Max.X--
			}

			maxDstW := max((sub.Dx()-1)/2, 1)
			maxDstH := max((sub.Dy()-1)/2, 1)
			dstW := 1 + int(dstMode)%maxDstW
			dstH := 1 + int(dstMode>>3)%maxDstH

			var epsX, epsY float32
			switch epsMode % 5 {
			case 1:
				epsX, epsY = 0.25, 0.25
			case -1:
				epsX, epsY = -0.25, -0.25
			case 2:
				epsX, epsY = 0.001, -0.001
			case -2:
				epsX, epsY = -0.001, 0.001
			}

			for req := 1; req <= maxMipmapLevel; req++ {
				got := clampMipmapLevelForRegion(sub, parentW, parentH, req)
				want := maxAlignedMipmapLevel(sub, parentW, parentH, req)
				if got != want {
					t.Fatalf("clampMipmapLevelForRegion(%v, %dx%d, %d) = %d, want %d", sub, parentW, parentH, req, got, want)
				}
			}

			verifyMipmapSubImageNoBleed(t, mipmapSubImageCase{
				parentW:         parentW,
				parentH:         parentH,
				sub:             sub,
				dstW:            dstW,
				dstH:            dstH,
				addr:            addr,
				srcRepeatCols:   repCols,
				srcRepeatRows:   repRows,
				srcEpsX:         epsX,
				srcEpsY:         epsY,
				seed:            seed,
				checkOracle:     true,
				requireMipLevel: 1,
			})
			return
		}

		// AddressRepeat: allow arbitrary 1px+ unaligned / odd-tail strict sub-images with repeat tiling.
		parentW := 3 + int(p1)%94 // [3, 96]
		parentH := 3 + int(p2)%94 // [3, 96]

		minX := int(p3) % parentW
		minY := int(p4) % parentH
		subW := 1 + int(p5)%(parentW-minX)
		subH := 1 + int(p6)%(parentH-minY)
		sub := image.Rect(minX, minY, minX+subW, minY+subH)

		// Ensure sub is a strict sub-image so at least one sentinel pixel exists outside sub.
		if sub == image.Rect(0, 0, parentW, parentH) {
			if parentW > 1 {
				sub.Max.X--
			} else {
				sub.Max.Y--
			}
		}

		// Ensure the tiled source span is wide enough to request at least mipmap level 1.
		for sub.Dx()*repCols < 3 {
			repCols++
		}
		for sub.Dy()*repRows < 3 {
			repRows++
		}

		spanW := sub.Dx() * repCols
		spanH := sub.Dy() * repRows
		maxDstW := max((spanW-1)/2, 1)
		maxDstH := max((spanH-1)/2, 1)
		dstW := 1 + int(dstMode)%maxDstW
		dstH := 1 + int(dstMode>>3)%maxDstH

		var epsX, epsY float32
		switch epsMode % 5 {
		case 1:
			epsX, epsY = 0.25, 0.25
		case -1:
			epsX, epsY = -0.25, -0.25
		case 2:
			epsX, epsY = 0.001, -0.001
		case -2:
			epsX, epsY = -0.001, 0.001
		}

		// Verify production clamp matches the independent oracle for every strict sub-image.
		for req := 1; req <= maxMipmapLevel; req++ {
			got := clampMipmapLevelForRegion(sub, parentW, parentH, req)
			want := maxAlignedMipmapLevel(sub, parentW, parentH, req)
			if got != want {
				t.Fatalf("clampMipmapLevelForRegion(%v, %dx%d, %d) = %d, want %d", sub, parentW, parentH, req, got, want)
			}
		}

		verifyMipmapSubImageNoBleed(t, mipmapSubImageCase{
			parentW:         parentW,
			parentH:         parentH,
			sub:             sub,
			dstW:            dstW,
			dstH:            dstH,
			addr:            addr,
			srcRepeatCols:   repCols,
			srcRepeatRows:   repRows,
			srcEpsX:         epsX,
			srcEpsY:         epsY,
			seed:            seed,
			checkOracle:     true,
			requireMipLevel: 1,
		})
	})
}
