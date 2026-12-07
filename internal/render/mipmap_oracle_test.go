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
	"fmt"
	"image"
	"math"
	"os"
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
// srcRepeatCols x srcRepeatRows times and shifted by srcEps) onto a dstW x dstH target
// sampling from chain[level] with the given address mode.
func cpuRenderShrunkQuad(chain []*cpuRGBAImage, level int, sub image.Rectangle, dstW, dstH int, srcRepeatCols, srcRepeatRows int, srcEpsX, srcEpsY float64, addr builtinshader.Address) *cpuRGBAImage {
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

	sx0 := float64(sub.Min.X) + srcEpsX
	sy0 := float64(sub.Min.Y) + srcEpsY
	sw := float64(sub.Dx() * srcRepeatCols)
	sh := float64(sub.Dy() * srcRepeatRows)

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

type mipmapSubImageCase struct {
	parentW, parentH int
	sub              image.Rectangle
	dstW, dstH       int
	addr             builtinshader.Address
	srcRepeatCols    int
	srcRepeatRows    int
	srcEpsX, srcEpsY float32
	seed             uint64
	// checkOracle enables per-pixel comparison against cpuRenderShrunkQuad.
	checkOracle    bool
	maxChannelDiff int
	// requireMipLevel > 0 asserts that mipmapLevelFor actually requests at least this level.
	requireMipLevel int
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
	var vs [4 * graphics.VertexFloatCount]float32
	graphics.QuadVerticesFromDstAndSrc(
		vs[:],
		0, 0, float32(tc.dstW), float32(tc.dstH),
		float32(tc.sub.Min.X)+tc.srcEpsX, float32(tc.sub.Min.Y)+tc.srcEpsY,
		float32(tc.sub.Min.X+tc.sub.Dx()*repCols)+tc.srcEpsX, float32(tc.sub.Min.Y+tc.sub.Dy()*repRows)+tc.srcEpsY,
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
	if err := loadError(); err != nil {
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
	chain := buildCPUMipmapChain(cpuBase, expectedLevel)
	want := cpuRenderShrunkQuad(chain, expectedLevel, tc.sub, tc.dstW, tc.dstH, repCols, repRows, float64(tc.srcEpsX), float64(tc.srcEpsY), tc.addr)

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
				addr: builtinshader.AddressClampToZero, srcEpsX: 0.05, srcEpsY: 0.05, seed: 51,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "L2_clamp_boundary_minus_eps",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 16, 48, 48), dstW: 6, dstH: 6,
				addr: builtinshader.AddressClampToZero, srcEpsX: -0.05, srcEpsY: -0.05, seed: 52,
				checkOracle: true, requireMipLevel: 2,
			},
		},
		{
			name: "L2_repeat_boundary_plus_eps",
			tc: mipmapSubImageCase{
				parentW: 64, parentH: 64,
				sub: image.Rect(16, 16, 48, 48), dstW: 6, dstH: 6,
				addr: builtinshader.AddressRepeat, srcEpsX: 0.25, srcEpsY: -0.25, seed: 53,
				checkOracle: true, requireMipLevel: 2,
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
// sub-image boundary cases from §2.1(3) and §4.1.1. In Wave 0 (before the 2^L alignment
// fix in mipmap.go), these subtests are skipped unless GGFX_TEST_UNALIGNED_MIPMAP=1 is set.
func TestMipmapSubImageUnalignedAndOddParent(t *testing.T) {
	if os.Getenv("GGFX_TEST_UNALIGNED_MIPMAP") == "" {
		t.Skip("enabled in Wave 1 with 2^L mipmap alignment fix")
	}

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

// FuzzMipmapSubImageAligned fuzzes 2^L-aligned sub-images across mipmap levels,
// address modes (ClampToZero / Repeat), and ±ε boundary shifts against the CPU oracle.
func FuzzMipmapSubImageAligned(f *testing.F) {
	// Seeds: levelHint, gridW, gridH, subMinX, subMinY, subW, subH, dstMode, addrMode, epsMode, seed
	f.Add(uint8(1), uint8(8), uint8(8), uint8(1), uint8(1), uint8(6), uint8(6), uint8(0), uint8(0), int8(0), uint64(1))
	f.Add(uint8(1), uint8(10), uint8(6), uint8(2), uint8(1), uint8(6), uint8(4), uint8(1), uint8(1), int8(1), uint64(2))
	f.Add(uint8(2), uint8(8), uint8(8), uint8(2), uint8(1), uint8(4), uint8(6), uint8(0), uint8(0), int8(-1), uint64(3))
	f.Add(uint8(2), uint8(12), uint8(10), uint8(3), uint8(2), uint8(6), uint8(5), uint8(2), uint8(1), int8(2), uint64(4))
	f.Add(uint8(3), uint8(8), uint8(8), uint8(1), uint8(2), uint8(6), uint8(4), uint8(0), uint8(0), int8(-2), uint64(5))
	f.Add(uint8(4), uint8(8), uint8(8), uint8(2), uint8(1), uint8(4), uint8(6), uint8(0), uint8(1), int8(0), uint64(6))

	f.Fuzz(func(t *testing.T, levelHint, gridW, gridH, subMinX, subMinY, subW, subH, dstMode, addrMode uint8, epsMode int8, seed uint64) {
		// Pick target mip level L in [1, 4] and align parent + sub-image to 2^L cells.
		level := 1 + int(levelHint%4)
		unit := 1 << level

		// Keep parent size bounded to <= 256 so each fuzz iteration runs quickly on GPU.
		// Need at least 3 cells per axis so a sub-image of >= 3 cells has a dst size strictly
		// inside (1/2^(L+1), 1/2^L), avoiding float32 boundary flips from L to L+1 under ±ε.
		maxCells := max(256/unit, 4)
		cellsW := 3 + int(gridW)%max(maxCells-2, 1)
		cellsH := 3 + int(gridH)%max(maxCells-2, 1)

		minCellX := int(subMinX) % max(cellsW-2, 1)
		minCellY := int(subMinY) % max(cellsH-2, 1)
		remW := cellsW - minCellX
		remH := cellsH - minCellY
		subCellsW := 3 + int(subW)%max(remW-2, 1)
		subCellsH := 3 + int(subH)%max(remH-2, 1)

		parentW := cellsW * unit
		parentH := cellsH * unit
		sub := image.Rect(
			minCellX*unit,
			minCellY*unit,
			(minCellX+subCellsW)*unit,
			(minCellY+subCellsH)*unit,
		)

		// Choose dst dimensions strictly inside (1/2^(level+1), 1/2^level):
		//   dstW / (subCellsW * 2^level) < 1 / 2^level      <=>  dstW <= subCellsW - 1
		//   dstW / (subCellsW * 2^level) > 1 / 2^(level+1)  <=>  dstW >= subCellsW/2 + 1
		// Because subCellsW >= 3, subCellsW/2 + 1 <= subCellsW - 1 always holds.
		loW := subCellsW/2 + 1
		hiW := subCellsW - 1
		loH := subCellsH/2 + 1
		hiH := subCellsH - 1
		dstW := loW + int(dstMode)%(hiW-loW+1)
		dstH := loH + int(dstMode>>2)%(hiH-loH+1)

		addr := builtinshader.AddressClampToZero
		if addrMode&1 == 1 {
			addr = builtinshader.AddressRepeat
		}

		var epsX, epsY float32
		switch epsMode % 5 {
		case 1:
			epsX, epsY = 0.001, 0.001
		case -1:
			epsX, epsY = -0.001, -0.001
		case 2:
			epsX, epsY = 0.25, -0.125
		case -2:
			epsX, epsY = -0.25, 0.125
		}

		verifyMipmapSubImageNoBleed(t, mipmapSubImageCase{
			parentW:         parentW,
			parentH:         parentH,
			sub:             sub,
			dstW:            dstW,
			dstH:            dstH,
			addr:            addr,
			srcEpsX:         epsX,
			srcEpsY:         epsY,
			seed:            seed,
			checkOracle:     true,
			requireMipLevel: level,
		})
	})
}
