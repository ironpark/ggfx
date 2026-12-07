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

package ggfx_test

import (
	"image"
	"image/color"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/render"
)

const passthrough3DShader = `
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(
		vec4f(v.position, 1.0),
		v.position,
		v.normal,
		v.uv,
		v.color,
		vec4f(0.0),
	);
}

fn fragment(v: Fragment3D) -> vec4f {
	return v.color;
}
`

func makeQuad3D(x0, y0, x1, y1, z float32, col [4]float32) ([]ggfx.Vertex, []uint16) {
	// Counter-clockwise in NDC (Y-up): bottom-left -> bottom-right -> top-right -> top-left.
	vs := []ggfx.Vertex{
		ggfx.Vertex3D([3]float32{x0, y0, z}, [3]float32{0, 0, 1}, [2]float32{0, 1}, col),
		ggfx.Vertex3D([3]float32{x1, y0, z}, [3]float32{0, 0, 1}, [2]float32{1, 1}, col),
		ggfx.Vertex3D([3]float32{x1, y1, z}, [3]float32{0, 0, 1}, [2]float32{1, 0}, col),
		ggfx.Vertex3D([3]float32{x0, y1, z}, [3]float32{0, 0, 1}, [2]float32{0, 0}, col),
	}
	return vs, []uint16{0, 1, 2, 0, 2, 3}
}

func Test3DDepthOcclusion(t *testing.T) {
	const w, h = 64, 64

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Is3D() {
		t.Fatal("NewShader3D: Is3D() = false, want true")
	}

	dst.Clear()
	dst.ClearDepth(1.0)

	// Draw NEAR red quad (z = 0.2) covering center BEFORE FAR blue quad (z = 0.8) covering whole image.
	nearVs, nearIs := makeQuad3D(-0.5, -0.5, 0.5, 0.5, 0.2, [4]float32{1, 0, 0, 1})
	farVs, farIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 0, 1, 1})

	op := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}
	dst.DrawTrianglesShader(nearVs, nearIs, s, op)
	dst.DrawTrianglesShader(farVs, farIs, s, op)

	red := color.RGBA{R: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}

	// Center must remain red (near won over far drawn later).
	if got := dst.At(w/2, h/2).(color.RGBA); got != red {
		t.Fatalf("center after near-then-far: got %v, want %v", got, red)
	}
	// Corners must be blue (far drew where depth was still 1.0).
	for _, pt := range []image.Point{{4, 4}, {w - 5, 4}, {4, h - 5}, {w - 5, h - 5}} {
		if got := dst.At(pt.X, pt.Y).(color.RGBA); got != blue {
			t.Fatalf("corner %v after near-then-far: got %v, want %v", pt, got, blue)
		}
	}

	// DepthLessEqual at exact z = 0.8 must overwrite blue corners, but NOT red center (z = 0.2).
	eqVs, eqIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 1, 0, 1})
	dst.DrawTrianglesShader(eqVs, eqIs, s, &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLessEqual,
		DepthWrite: true,
	})
	green := color.RGBA{G: 0xff, A: 0xff}
	if got := dst.At(w/2, h/2).(color.RGBA); got != red {
		t.Fatalf("center after DepthLessEqual(0.8): got %v, want %v", got, red)
	}
	if got := dst.At(4, 4).(color.RGBA); got != green {
		t.Fatalf("corner after DepthLessEqual(0.8): got %v, want %v", got, green)
	}

	// DepthWrite: false must pass depth test (0.1 < 0.2) without updating depth buffer,
	// so a subsequent draw at z = 0.15 still passes against the original 0.2 depth.
	noWriteVs, noWriteIs := makeQuad3D(-0.25, -0.25, 0.25, 0.25, 0.1, [4]float32{1, 1, 0, 1})
	dst.DrawTrianglesShader(noWriteVs, noWriteIs, s, &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: false,
	})
	yellow := color.RGBA{R: 0xff, G: 0xff, A: 0xff}
	if got := dst.At(w/2, h/2).(color.RGBA); got != yellow {
		t.Fatalf("center after DepthWrite=false(0.1): got %v, want %v", got, yellow)
	}

	overVs, overIs := makeQuad3D(-0.25, -0.25, 0.25, 0.25, 0.15, [4]float32{0, 1, 1, 1})
	dst.DrawTrianglesShader(overVs, overIs, s, &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	})
	cyan := color.RGBA{G: 0xff, B: 0xff, A: 0xff}
	if got := dst.At(w/2, h/2).(color.RGBA); got != cyan {
		t.Fatalf("center after z=0.15 over DepthWrite=false(0.1): got %v, want %v", got, cyan)
	}
}

func Test3DClearDepth(t *testing.T) {
	const w, h = 32, 32

	// Safe no-op on non-depth image.
	plain := ggfx.NewImage(w, h)
	plain.ClearDepth(1.0)

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}

	op := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}

	red := color.RGBA{R: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}

	// 1. Mid-pass ClearDepth(1.0) without ReadPixels in between: far blue must overwrite near red.
	dst.Clear()
	dst.ClearDepth(1.0)
	nearVs, nearIs := makeQuad3D(-1, -1, 1, 1, 0.2, [4]float32{1, 0, 0, 1})
	farVs, farIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 0, 1, 1})
	dst.DrawTrianglesShader(nearVs, nearIs, s, op)
	dst.ClearDepth(1.0)
	dst.DrawTrianglesShader(farVs, farIs, s, op)

	if got := dst.At(w/2, h/2).(color.RGBA); got != blue {
		t.Fatalf("after mid-pass ClearDepth(1.0): got %v, want %v", got, blue)
	}

	// 2. ClearDepth(0.5) after ReadPixels: z=0.8 must be rejected, z=0.3 must pass.
	dst.ClearDepth(0.5)
	rejectVs, rejectIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{1, 0, 0, 1})
	dst.DrawTrianglesShader(rejectVs, rejectIs, s, op)
	if got := dst.At(w/2, h/2).(color.RGBA); got != blue {
		t.Fatalf("after ClearDepth(0.5) + draw z=0.8: got %v, want %v (red=%v)", got, blue, red)
	}

	acceptVs, acceptIs := makeQuad3D(-1, -1, 1, 1, 0.3, [4]float32{0, 1, 0, 1})
	dst.DrawTrianglesShader(acceptVs, acceptIs, s, op)
	if got := dst.At(w/2, h/2).(color.RGBA); got != green {
		t.Fatalf("after ClearDepth(0.5) + draw z=0.3: got %v, want %v", got, green)
	}
}

func Test3DCullModeAndWinding(t *testing.T) {
	const w, h = 64, 64

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s, err := ggfx.NewShader3D([]byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, v.color, vec4f(0.0));
}

fn fragment(v: Fragment3D) -> vec4f {
	if (front_facing()) {
		return vec4f(1.0, 0.0, 0.0, 1.0);
	}
	return vec4f(0.0, 0.0, 1.0, 1.0);
}
`))
	if err != nil {
		t.Fatal(err)
	}

	// Left triangle: CCW in NDC (front-facing).
	// Right triangle: CW in NDC (back-facing).
	vs := []ggfx.Vertex{
		// CCW on left half: x in [-0.9, -0.1], y in [-0.8, +0.8]
		ggfx.Vertex3D([3]float32{-0.9, -0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
		ggfx.Vertex3D([3]float32{-0.1, -0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
		ggfx.Vertex3D([3]float32{-0.5, 0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
		// CW on right half: x in [+0.1, +0.9], y in [-0.8, +0.8]
		ggfx.Vertex3D([3]float32{0.1, -0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
		ggfx.Vertex3D([3]float32{0.5, 0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
		ggfx.Vertex3D([3]float32{0.9, -0.8, 0.5}, [3]float32{0, 0, 1}, [2]float32{}, [4]float32{1, 1, 1, 1}),
	}
	is := []uint16{0, 1, 2, 3, 4, 5}

	leftPt := image.Pt(w/4, h/2)
	rightPt := image.Pt(3*w/4, h/2)

	red := color.RGBA{R: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}
	empty := color.RGBA{}

	cases := []struct {
		name      string
		cull      ggfx.CullMode
		wantLeft  color.RGBA
		wantRight color.RGBA
	}{
		{"CullNone", ggfx.CullNone, red, blue},
		{"CullBack", ggfx.CullBack, red, empty},
		{"CullFront", ggfx.CullFront, empty, blue},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst.Clear()
			dst.ClearDepth(1.0)
			dst.DrawTrianglesShader(vs, is, s, &ggfx.DrawTrianglesShaderOptions{
				Blend:      ggfx.BlendCopy,
				DepthTest:  ggfx.DepthLess,
				DepthWrite: true,
				CullMode:   tc.cull,
			})
			if got := dst.At(leftPt.X, leftPt.Y).(color.RGBA); got != tc.wantLeft {
				t.Errorf("left (CCW/front) pixel: got %v, want %v", got, tc.wantLeft)
			}
			if got := dst.At(rightPt.X, rightPt.Y).(color.RGBA); got != tc.wantRight {
				t.Errorf("right (CW/back) pixel: got %v, want %v", got, tc.wantRight)
			}
		})
	}
}

// perspectiveRHZeroToOne builds a column-major right-handed perspective matrix
// looking down -Z with Y-up and depth mapped to [0, 1].
func perspectiveRHZeroToOne(fovYRad, aspect, near, far float32) [16]float32 {
	f := 1.0 / float32(math.Tan(float64(fovYRad)/2.0))
	return [16]float32{
		f / aspect, 0, 0, 0,
		0, f, 0, 0,
		0, 0, far / (near - far), -1,
		0, 0, (near * far) / (near - far), 0,
	}
}

func mulMat4(a, b [16]float32) [16]float32 {
	var out [16]float32
	for col := range 4 {
		for row := range 4 {
			var sum float32
			for k := range 4 {
				sum += a[k*4+row] * b[col*4+k]
			}
			out[col*4+row] = sum
		}
	}
	return out
}

func translateMat4(tx, ty, tz float32) [16]float32 {
	return [16]float32{
		1, 0, 0, 0,
		0, 1, 0, 0,
		0, 0, 1, 0,
		tx, ty, tz, 1,
	}
}

func makeQuadrantTexture(unmanaged bool) *ggfx.Image {
	const size = 16
	var img *ggfx.Image
	if unmanaged {
		img = ggfx.NewImageWithOptions(image.Rect(0, 0, size, size), &ggfx.NewImageOptions{
			Unmanaged: true,
		})
	} else {
		img = ggfx.NewImage(size, size)
	}
	pix := make([]byte, size*size*4)
	for y := range size {
		for x := range size {
			var c color.RGBA
			switch {
			case x < size/2 && y < size/2:
				c = color.RGBA{R: 0xff, A: 0xff} // top-left: red
			case x >= size/2 && y < size/2:
				c = color.RGBA{G: 0xff, A: 0xff} // top-right: green
			case x < size/2 && y >= size/2:
				c = color.RGBA{B: 0xff, A: 0xff} // bottom-left: blue
			default:
				c = color.RGBA{R: 0xff, G: 0xff, A: 0xff} // bottom-right: yellow
			}
			off := (y*size + x) * 4
			pix[off+0] = c.R
			pix[off+1] = c.G
			pix[off+2] = c.B
			pix[off+3] = c.A
		}
	}
	img.WritePixels(pix)
	return img
}

func Test3DShaderMVPUniformsAndTextureSampling(t *testing.T) {
	s, err := ggfx.NewShader3D([]byte(`
struct Uniforms {
	mvp: mat4x4f,
	tint: vec4f,
	use_clamp: u32,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn vertex(v: Vertex3D) -> VertexOut3D {
	return VertexOut3D(
		u.mvp * vec4f(v.position, 1.0),
		v.position,
		v.normal,
		v.uv,
		v.color,
		vec4f(0.0),
	);
}

fn fragment(v: Fragment3D) -> vec4f {
	if (!src0_has_texture()) {
		return vec4f(0.5, 0.25, 0.75, 1.0);
	}
	var tex: vec4f;
	if (u.use_clamp != 0u) {
		tex = sample_src0_clamp(v.uv);
	} else {
		tex = sample_src0(v.uv);
	}
	return tex * v.color * u.tint;
}
`))
	if err != nil {
		t.Fatal(err)
	}

	// Test both a power-of-two size (64x64, internally padded to 80x80) and a non-multiple-of-16 size (50x37).
	for _, sz := range []image.Point{{64, 64}, {50, 37}} {
		for _, unmanagedSrc := range []bool{false, true} {
			name := "atlas"
			if unmanagedSrc {
				name = "unmanaged"
			}
			t.Run(name+"_"+sz.String(), func(t *testing.T) {
				dst := ggfx.NewImageWithOptions(image.Rect(0, 0, sz.X, sz.Y), &ggfx.NewImageOptions{
					Depth: true,
				})
				defer dst.Deallocate()

				src := makeQuadrantTexture(unmanagedSrc)
				defer src.Deallocate()

				// Camera at (0, 0, 2) looking down -Z with 90 deg vertical FOV.
				// At z_world = 0 (z_view = -2), visible half-height = 2, half-width = 2*aspect.
				aspect := float32(sz.X) / float32(sz.Y)
				proj := perspectiveRHZeroToOne(math.Pi/2, aspect, 0.5, 10.0)
				view := translateMat4(0, 0, -2)
				mvp := mulMat4(proj, view)

				hw := 2.0 * aspect
				const hh float32 = 2.0
				white := [4]float32{1, 1, 1, 1}
				// CCW quad filling the viewport exactly:
				// UV (0,0) = top-left (red), UV (1,0) = top-right (green),
				// UV (0,1) = bottom-left (blue), UV (1,1) = bottom-right (yellow).
				vs := []ggfx.Vertex{
					ggfx.Vertex3D([3]float32{-hw, -hh, 0}, [3]float32{0, 0, 1}, [2]float32{0, 1}, white),
					ggfx.Vertex3D([3]float32{hw, -hh, 0}, [3]float32{0, 0, 1}, [2]float32{1, 1}, white),
					ggfx.Vertex3D([3]float32{hw, hh, 0}, [3]float32{0, 0, 1}, [2]float32{1, 0}, white),
					ggfx.Vertex3D([3]float32{-hw, hh, 0}, [3]float32{0, 0, 1}, [2]float32{0, 0}, white),
				}
				is := []uint16{0, 1, 2, 0, 2, 3}

				u := s.NewUniforms()
				u.SetSlice("mvp", mvp[:])
				u.SetSlice("tint", []float32{1, 1, 1, 1})
				u.Set("use_clamp", uint32(0))

				dst.Clear()
				dst.ClearDepth(1.0)
				dst.DrawTrianglesShader(vs, is, s, &ggfx.DrawTrianglesShaderOptions{
					Blend:      ggfx.BlendCopy,
					DepthTest:  ggfx.DepthLess,
					DepthWrite: true,
					CullMode:   ggfx.CullBack,
					Images:     [4]*ggfx.Image{src},
					Uniforms:   u,
				})

				red := color.RGBA{R: 0xff, A: 0xff}
				green := color.RGBA{G: 0xff, A: 0xff}
				blue := color.RGBA{B: 0xff, A: 0xff}
				yellow := color.RGBA{R: 0xff, G: 0xff, A: 0xff}

				checks := []struct {
					label string
					pt    image.Point
					want  color.RGBA
				}{
					{"top-left", image.Pt(sz.X/4, sz.Y/4), red},
					{"top-right", image.Pt(3*sz.X/4, sz.Y/4), green},
					{"bottom-left", image.Pt(sz.X/4, 3*sz.Y/4), blue},
					{"bottom-right", image.Pt(3*sz.X/4, 3*sz.Y/4), yellow},
				}
				for _, c := range checks {
					got := dst.At(c.pt.X, c.pt.Y).(color.RGBA)
					if !sameColors(got, c.want, 2) {
						t.Errorf("%s (%v): got %v, want %v", c.label, c.pt, got, c.want)
					}
				}

				// Verify repeat wrap vs clamp wrap using out-of-range UV (1.25, 1.25).
				wrapVs := []ggfx.Vertex{
					ggfx.Vertex3D([3]float32{-hw, -hh, 0}, [3]float32{0, 0, 1}, [2]float32{1.25, 1.25}, white),
					ggfx.Vertex3D([3]float32{hw, -hh, 0}, [3]float32{0, 0, 1}, [2]float32{1.25, 1.25}, white),
					ggfx.Vertex3D([3]float32{hw, hh, 0}, [3]float32{0, 0, 1}, [2]float32{1.25, 1.25}, white),
					ggfx.Vertex3D([3]float32{-hw, hh, 0}, [3]float32{0, 0, 1}, [2]float32{1.25, 1.25}, white),
				}
				dst.Clear()
				dst.ClearDepth(1.0)
				u.Set("use_clamp", uint32(0))
				dst.DrawTrianglesShader(wrapVs, is, s, &ggfx.DrawTrianglesShaderOptions{
					Blend:      ggfx.BlendCopy,
					DepthTest:  ggfx.DepthLess,
					DepthWrite: true,
					Images:     [4]*ggfx.Image{src},
					Uniforms:   u,
				})
				if got := dst.At(sz.X/2, sz.Y/2).(color.RGBA); !sameColors(got, red, 2) {
					t.Errorf("sample_src0 repeat(1.25,1.25): got %v, want %v", got, red)
				}

				dst.Clear()
				dst.ClearDepth(1.0)
				u.Set("use_clamp", uint32(1))
				dst.DrawTrianglesShader(wrapVs, is, s, &ggfx.DrawTrianglesShaderOptions{
					Blend:      ggfx.BlendCopy,
					DepthTest:  ggfx.DepthLess,
					DepthWrite: true,
					Images:     [4]*ggfx.Image{src},
					Uniforms:   u,
				})
				if got := dst.At(sz.X/2, sz.Y/2).(color.RGBA); !sameColors(got, yellow, 2) {
					t.Errorf("sample_src0_clamp(1.25,1.25): got %v, want %v", got, yellow)
				}

				// Verify src0_has_texture() == false when Images[0] == nil.
				dst.Clear()
				dst.ClearDepth(1.0)
				dst.DrawTrianglesShader(vs, is, s, &ggfx.DrawTrianglesShaderOptions{
					Blend:      ggfx.BlendCopy,
					DepthTest:  ggfx.DepthLess,
					DepthWrite: true,
					Uniforms:   u,
				})
				wantNoTex := color.RGBA{R: 0x80, G: 0x40, B: 0xbf, A: 0xff}
				if got := dst.At(sz.X/2, sz.Y/2).(color.RGBA); !sameColors(got, wantNoTex, 2) {
					t.Errorf("src0_has_texture()==false: got %v, want %v", got, wantNoTex)
				}
			})
		}
	}
}

func Test3DAnd2DInteropOnDepthImage(t *testing.T) {
	const w, h = 64, 64

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s3d, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}
	s2d, err := ggfx.NewShader([]byte(`
fn fragment(v: Vertex) -> vec4f {
	return vec4f(0.0, 1.0, 0.0, 1.0);
}
`))
	if err != nil {
		t.Fatal(err)
	}
	if s2d.Is3D() {
		t.Fatal("NewShader: Is3D() = true, want false")
	}

	// 1. 2D Fill background.
	bg := color.RGBA{R: 0x20, G: 0x20, B: 0x20, A: 0xff}
	dst.Fill(bg)
	dst.ClearDepth(1.0)

	// 2. 3D red quad in center.
	vs, is := makeQuad3D(-0.5, -0.5, 0.5, 0.5, 0.5, [4]float32{1, 0, 0, 1})
	dst.DrawTrianglesShader(vs, is, s3d, &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	})

	// 3. 2D green rect in top-left corner (should not disturb depth or fail).
	dst.DrawRectShader(12, 12, s2d, nil)

	red := color.RGBA{R: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}

	if got := dst.At(4, 4).(color.RGBA); got != green {
		t.Errorf("2D rect pixel: got %v, want %v", got, green)
	}
	if got := dst.At(w/2, h/2).(color.RGBA); got != red {
		t.Errorf("3D center pixel: got %v, want %v", got, red)
	}
	if got := dst.At(w-4, h-4).(color.RGBA); got != bg {
		t.Errorf("2D fill background pixel: got %v, want %v", got, bg)
	}
}

func Test3DVertexTextureRejected(t *testing.T) {
	_, err := ggfx.NewShader3D([]byte(`
fn vertex(v: Vertex3D) -> VertexOut3D {
	let c = sample_src0(v.uv);
	return VertexOut3D(vec4f(v.position, 1.0), v.position, v.normal, v.uv, c, vec4f(0.0));
}
fn fragment(v: Fragment3D) -> vec4f {
	return v.color;
}
`))
	if err == nil {
		t.Fatal("NewShader3D with vertex texture read succeeded, want error")
	}
	if !strings.Contains(err.Error(), "vertex stage cannot read source texture") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func Test3DClearDepthSubImage(t *testing.T) {
	const w, h = 64, 64

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}

	op := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}

	red := color.RGBA{R: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}
	green := color.RGBA{G: 0xff, A: 0xff}

	// 1. Fresh image: sub-image ClearDepth(0.5) on left half must initialize right half to 1.0
	//    and clear only left half to 0.5.
	leftSub := dst.SubImage(image.Rect(0, 0, w/2, h)).(*ggfx.Image)
	rightSub := dst.SubImage(image.Rect(w/2, 0, w, h)).(*ggfx.Image)
	dst.Clear()
	leftSub.ClearDepth(0.5)

	// Draw z=0.7 across full image: must be rejected on left half (0.7 < 0.5 is false)
	// and accepted on right half (0.7 < 1.0 is true).
	midVs, midIs := makeQuad3D(-1, -1, 1, 1, 0.7, [4]float32{0, 1, 0, 1})
	dst.DrawTrianglesShader(midVs, midIs, s, op)
	if got := dst.At(w/4, h/2).(color.RGBA); got != (color.RGBA{}) {
		t.Fatalf("left half after fresh sub-image ClearDepth(0.5) + z=0.7: got %v, want transparent", got)
	}
	if got := dst.At(3*w/4, h/2).(color.RGBA); got != green {
		t.Fatalf("right half after fresh sub-image ClearDepth(0.5) + z=0.7: got %v, want %v", got, green)
	}

	// 2. Draw near red quad (z=0.2) across full image, then ClearDepth(1.0) on left sub-image only.
	dst.Clear()
	dst.ClearDepth(1.0)
	nearVs, nearIs := makeQuad3D(-1, -1, 1, 1, 0.2, [4]float32{1, 0, 0, 1})
	dst.DrawTrianglesShader(nearVs, nearIs, s, op)

	// Empty sub-images must be safe no-ops and preserve depth everywhere.
	dst.SubImage(image.Rect(0, 0, 0, 0)).(*ggfx.Image).ClearDepth(1.0)
	dst.SubImage(image.Rect(w, h, w+10, h+10)).(*ggfx.Image).ClearDepth(1.0)

	// Clear only left half depth to 1.0 (using clamped value > 1.0 -> 1.0).
	leftSub.ClearDepth(2.5)

	// Draw far blue quad (z=0.8) across full image.
	farVs, farIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 0, 1, 1})
	dst.DrawTrianglesShader(farVs, farIs, s, op)

	if got := dst.At(w/4, h/2).(color.RGBA); got != blue {
		t.Fatalf("left half after leftSub.ClearDepth(2.5) + z=0.8: got %v, want %v", got, blue)
	}
	if got := dst.At(3*w/4, h/2).(color.RGBA); got != red {
		t.Fatalf("right half after leftSub.ClearDepth(2.5) + z=0.8: got %v, want %v (depth must be preserved)", got, red)
	}

	// 3. NaN depth must be treated as 1.0, and negative depth clamped to 0.0.
	rightSub.ClearDepth(float32(math.NaN()))
	leftSub.ClearDepth(-5.0)
	// Draw green at z=0.5: right half (cleared to 1.0) passes; left half (clamped to 0.0) rejects.
	halfVs, halfIs := makeQuad3D(-1, -1, 1, 1, 0.5, [4]float32{0, 1, 0, 1})
	dst.DrawTrianglesShader(halfVs, halfIs, s, op)
	if got := dst.At(w/4, h/2).(color.RGBA); got != blue {
		t.Fatalf("left half after ClearDepth(-5.0) + z=0.5: got %v, want %v", got, blue)
	}
	if got := dst.At(3*w/4, h/2).(color.RGBA); got != green {
		t.Fatalf("right half after ClearDepth(NaN) + z=0.5: got %v, want %v", got, green)
	}
}

func Test3DContractGuards(t *testing.T) {
	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, 16, 16), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s3d, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}
	s2d, err := ggfx.NewShader([]byte(`
fn fragment(v: Vertex) -> vec4f {
	return vec4f(0.0, 1.0, 0.0, 1.0);
}
`))
	if err != nil {
		t.Fatal(err)
	}

	assertPanicContains := func(name, wantSubstr string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s: did not panic, want panic containing %q", name, wantSubstr)
			}
			msg, ok := r.(string)
			if !ok || !strings.Contains(msg, wantSubstr) {
				t.Fatalf("%s: panic = %v, want substring %q", name, r, wantSubstr)
			}
		}()
		fn()
	}

	assertPanicContains("DrawRectShader with 3D shader", "DrawRectShader cannot be used with a 3D shader", func() {
		dst.DrawRectShader(16, 16, s3d, nil)
	})

	vs := []ggfx.Vertex{
		{DstX: 0, DstY: 0},
		{DstX: 16, DstY: 0},
		{DstX: 0, DstY: 16},
	}
	is := []uint16{0, 1, 2}

	assertPanicContains("DrawTrianglesShader 2D with DepthTest", "DepthTest and DepthWrite require a 3D shader", func() {
		dst.DrawTrianglesShader(vs, is, s2d, &ggfx.DrawTrianglesShaderOptions{
			DepthTest: ggfx.DepthLess,
		})
	})

	assertPanicContains("DrawTrianglesShader 2D with DepthWrite", "DepthTest and DepthWrite require a 3D shader", func() {
		dst.DrawTrianglesShader(vs, is, s2d, &ggfx.DrawTrianglesShaderOptions{
			DepthWrite: true,
		})
	})

	// 2D shader with CullMode only (DepthNone + !DepthWrite) must succeed.
	dst.DrawTrianglesShader(vs, is, s2d, &ggfx.DrawTrianglesShaderOptions{
		CullMode: ggfx.CullBack,
	})
}

func Test3DDepthPreservedAcross2DInterleave(t *testing.T) {
	const w, h = 64, 64

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s3d, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}
	s2d, err := ggfx.NewShader([]byte(`
fn fragment(v: Vertex) -> vec4f {
	return vec4f(0.0, 1.0, 0.0, 1.0);
}
`))
	if err != nil {
		t.Fatal(err)
	}

	op3d := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}

	dst.Clear()
	dst.ClearDepth(1.0)

	// 1. 3D draw: near red quad (z=0.2) in center.
	nearVs, nearIs := makeQuad3D(-0.5, -0.5, 0.5, 0.5, 0.2, [4]float32{1, 0, 0, 1})
	dst.DrawTrianglesShader(nearVs, nearIs, s3d, op3d)

	// 2. 2D draw: green rect in top-left corner (must NOT clear or overwrite center depth).
	dst.DrawRectShader(12, 12, s2d, nil)

	// 3. 3D draw WITHOUT ClearDepth: far blue quad (z=0.8) across full image.
	farVs, farIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 0, 1, 1})
	dst.DrawTrianglesShader(farVs, farIs, s3d, op3d)

	red := color.RGBA{R: 0xff, A: 0xff}
	blue := color.RGBA{B: 0xff, A: 0xff}

	// Center must STILL be red (z=0.2 depth survived the 2D draw and rejected z=0.8).
	if got := dst.At(w/2, h/2).(color.RGBA); got != red {
		t.Fatalf("center after 3D -> 2D -> 3D: got %v, want %v", got, red)
	}
	// Bottom-right corner had depth 1.0 and must now be blue.
	if got := dst.At(w-4, h-4).(color.RGBA); got != blue {
		t.Fatalf("corner after 3D -> 2D -> 3D: got %v, want %v", got, blue)
	}
}

func Test3DDeferredClearDepthOrdering(t *testing.T) {
	const w, h = 32, 32

	dst := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer dst.Deallocate()

	s, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}

	// TestMain runs inside an open frame. End the frame so operations below are deferred,
	// and always restore an open frame before returning.
	if err := render.EndFrame(); err != nil {
		t.Fatalf("EndFrame: %v", err)
	}
	reopened := false
	defer func() {
		if !reopened {
			if err := render.BeginFrame(); err != nil {
				t.Errorf("BeginFrame cleanup: %v", err)
			}
		}
	}()

	op := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}

	// Enqueue out-of-frame: Clear -> ClearDepth(1.0) -> near red (z=0.2) -> ClearDepth(1.0) -> far blue (z=0.8).
	// If deferred ordering is preserved, far blue overwrites near red.
	dst.Clear()
	dst.ClearDepth(1.0)
	nearVs, nearIs := makeQuad3D(-1, -1, 1, 1, 0.2, [4]float32{1, 0, 0, 1})
	farVs, farIs := makeQuad3D(-1, -1, 1, 1, 0.8, [4]float32{0, 0, 1, 1})
	dst.DrawTrianglesShader(nearVs, nearIs, s, op)
	dst.ClearDepth(1.0)
	dst.DrawTrianglesShader(farVs, farIs, s, op)

	if err := render.BeginFrame(); err != nil {
		t.Fatalf("BeginFrame: %v", err)
	}
	reopened = true

	blue := color.RGBA{B: 0xff, A: 0xff}
	if got := dst.At(w/2, h/2).(color.RGBA); got != blue {
		t.Fatalf("after deferred ClearDepth + 3D draws: got %v, want %v", got, blue)
	}
}

func Test3DDepthImageMemoryAccounting(t *testing.T) {
	const w, h = 64, 64

	var before ggfx.DebugInfo
	ggfx.ReadDebugInfo(&before)

	depthImg := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{
		Depth: true,
	})
	defer depthImg.Deallocate()
	// Force GPU backend allocation.
	depthImg.ClearDepth(1.0)

	var afterDepth ggfx.DebugInfo
	ggfx.ReadDebugInfo(&afterDepth)

	// Unmanaged images add 1px padding and round up to InternalImageSize.
	iw := int64(graphics.InternalImageSize(w + 1))
	ih := int64(graphics.InternalImageSize(h + 1))
	wantDelta := (4 + 4) * iw * ih // 4 B/px RGBA8 + 4 B/px D32F

	if got := afterDepth.TotalGPUImageMemoryUsageInBytes - before.TotalGPUImageMemoryUsageInBytes; got != wantDelta {
		t.Errorf("TotalGPUImageMemoryUsageInBytes delta = %d, want %d (RGBA8+D32F for %dx%d)", got, wantDelta, iw, ih)
	}
	if got := afterDepth.Isolated.Bytes - before.Isolated.Bytes; got != wantDelta {
		t.Errorf("Isolated.Bytes delta = %d, want %d (RGBA8+D32F for %dx%d)", got, wantDelta, iw, ih)
	}
}

// Test3DZeroCopyVerticesSafeOnImmediateReuse verifies that passing 3D vertices without the initial
// scratch copy neither mutates the caller's slice nor breaks immediate mutation/reuse after return.
func Test3DZeroCopyVerticesSafeOnImmediateReuse(t *testing.T) {
	const w, h = 16, 16
	dst0 := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{Depth: true})
	defer dst0.Deallocate()
	dst1 := ggfx.NewImageWithOptions(image.Rect(0, 0, w, h), &ggfx.NewImageOptions{Depth: true})
	defer dst1.Deallocate()

	s, err := ggfx.NewShader3D([]byte(passthrough3DShader))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Dispose()

	vs, is := makeQuad3D(-1, -1, 1, 1, 0.5, [4]float32{1, 0, 0, 1})
	orig := append([]ggfx.Vertex(nil), vs...)
	op := &ggfx.DrawTrianglesShaderOptions{
		Blend:      ggfx.BlendCopy,
		DepthTest:  ggfx.DepthLess,
		DepthWrite: true,
	}

	dst0.ClearDepth(1.0)
	dst0.DrawTrianglesShader(vs, is, s, op)

	// Caller's vertices must be untouched.
	for k := range vs {
		if vs[k] != orig[k] {
			t.Fatalf("caller vertices[%d] mutated: got %+v, want %+v", k, vs[k], orig[k])
		}
	}

	// Mutate the same vertex slice immediately to green and draw to dst1.
	for k := range vs {
		vs[k].ColorR = 0
		vs[k].ColorG = 1
	}
	dst1.ClearDepth(1.0)
	dst1.DrawTrianglesShader(vs, is, s, op)

	if got, want := dst0.At(w/2, h/2).(color.RGBA), (color.RGBA{R: 0xff, A: 0xff}); got != want {
		t.Errorf("dst0: got %v, want %v", got, want)
	}
	if got, want := dst1.At(w/2, h/2).(color.RGBA), (color.RGBA{G: 0xff, A: 0xff}); got != want {
		t.Errorf("dst1: got %v, want %v", got, want)
	}
}
