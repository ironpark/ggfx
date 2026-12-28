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

package gpu3d

import (
	"image"
	"math"
	"strings"
	"testing"
)

// fakeBuffer, fakeTexture, fakePipeline, and fakeDevice implement the
// interfaces without a backend. The validation tests use them as
// non-nil resources.
type fakeBuffer struct{}

func (fakeBuffer) Update(off int, p []byte) error { return nil }
func (fakeBuffer) Close()                         {}

type fakeTexture struct{}

func (fakeTexture) Update(r image.Rectangle, p []byte, stride int) error { return nil }
func (fakeTexture) Clear(c [4]float32) error                             { return nil }
func (fakeTexture) Read(r image.Rectangle, stride int) ([]byte, error)   { return nil, nil }
func (fakeTexture) ClearDepthStencil(DepthStencilClear) error            { return nil }
func (fakeTexture) Close()                                               {}

type fakePipeline struct{}

func (fakePipeline) Close() {}

type fakeDevice struct{}

func (fakeDevice) AdapterName() string                        { return "fake" }
func (fakeDevice) NewBuffer(BufferDesc) (Buffer, error)       { return fakeBuffer{}, nil }
func (fakeDevice) NewTexture(TextureDesc) (Texture, error)    { return fakeTexture{}, nil }
func (fakeDevice) NewPipeline(PipelineDesc) (Pipeline, error) { return fakePipeline{}, nil }
func (fakeDevice) Draw(DrawCall) error                        { return nil }
func (fakeDevice) CopyTexture(TextureCopy) error              { return nil }
func (fakeDevice) ShaderLanguage() ShaderLanguage             { return ShaderHLSL }
func (fakeDevice) TextureMemoryBytes(d TextureDesc) int       { return d.MemoryBytes() }
func (fakeDevice) RequiresVertexBoundsCheck() bool            { return false }
func (fakeDevice) Lost() error                                { return nil }
func (fakeDevice) Close()                                     {}

// The compiler confirms that the fakes implement the interfaces.
var (
	_ Buffer   = fakeBuffer{}
	_ Texture  = fakeTexture{}
	_ Pipeline = fakePipeline{}
	_ Device   = fakeDevice{}
)

// validator is implemented by every descriptor.
type validator interface{ Validate() error }

// editCase changes a valid value and names the field that must be reported.
type editCase[T validator] struct {
	name  string
	edit  func(*T) // nil keeps the valid value
	field string   // empty when the edited value must be valid
}

// runEditCases applies each edit to a copy of base and calls Validate.
func runEditCases[T validator](t *testing.T, base T, cases []editCase[T]) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := base
			if tc.edit != nil {
				tc.edit(&v)
			}
			expectError(t, v.Validate(), tc.field)
		})
	}
}

// expectError fails the test when err does not match field.
// An empty field means that err must be nil.
func expectError(t *testing.T, err error, field string) {
	t.Helper()
	if field == "" {
		if err != nil {
			t.Fatalf("got error %q, want nil", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("got nil, want an error that names %s", field)
	}
	if !strings.HasPrefix(err.Error(), "gpu3d: ") {
		t.Errorf("error %q does not start with %q", err, "gpu3d: ")
	}
	if !strings.Contains(err.Error(), field) {
		t.Errorf("error %q does not name %s", err, field)
	}
}

// validPipeline returns a pipeline that passes Validate.
func validPipeline() PipelineDesc {
	return PipelineDesc{
		VertexSource:   "vs",
		FragmentSource: "fs",
		VertexEntry:    "vs_main",
		FragmentEntry:  "fs_main",
		Attributes:     []Attribute{{Slot: 0, Buffer: 0, Offset: 0, Format: FormatRGB32F}},
	}
}

// validDrawCall returns a draw that passes Validate.
func validDrawCall() DrawCall {
	return DrawCall{
		Target:        fakeTexture{},
		Pipeline:      fakePipeline{},
		VertexBuffers: []VertexBuffer{{Buffer: fakeBuffer{}, Stride: 16, Offset: 0}},
		Viewport:      Viewport{W: 64, H: 64, MinZ: 0, MaxZ: 1},
		Scissor:       image.Rect(0, 0, 64, 64),
		First:         0,
		Count:         3,
		BaseVertex:    0,
	}
}

// manyAttributes returns n attributes. Attribute i uses slot i % 16.
func manyAttributes(n int) []Attribute {
	attrs := make([]Attribute, n)
	for i := range attrs {
		attrs[i] = Attribute{Slot: i % 16, Buffer: 0, Offset: 0, Format: FormatRGB32F}
	}
	return attrs
}

// manyVertexBuffers returns n valid vertex buffers.
func manyVertexBuffers(n int) []VertexBuffer {
	vbs := make([]VertexBuffer, n)
	for i := range vbs {
		vbs[i] = VertexBuffer{Buffer: fakeBuffer{}, Stride: 16, Offset: 0}
	}
	return vbs
}

// withIndex returns an edit that binds an index buffer with a size and an offset.
func withIndex(size, offset int) func(*DrawCall) {
	return func(c *DrawCall) {
		c.IndexBuffer = fakeBuffer{}
		c.IndexSize = size
		c.IndexOffset = offset
	}
}

// blendFactorFields lists the four factor fields of Blend.
var blendFactorFields = []struct {
	field string
	set   func(*Blend, uint8)
}{
	{"Blend.SrcRGB", func(b *Blend, v uint8) { b.SrcRGB = v }},
	{"Blend.DstRGB", func(b *Blend, v uint8) { b.DstRGB = v }},
	{"Blend.SrcA", func(b *Blend, v uint8) { b.SrcA = v }},
	{"Blend.DstA", func(b *Blend, v uint8) { b.DstA = v }},
}

// setTo returns an edit that stores v with set.
func setTo(set func(*Blend, uint8), v uint8) func(*Blend) {
	return func(b *Blend) { set(b, v) }
}

// TestFakesImplementInterfaces calls the fakes through the interfaces.
func TestFakesImplementInterfaces(t *testing.T) {
	var d Device = fakeDevice{}
	if d.AdapterName() == "" {
		t.Fatal("AdapterName is empty")
	}
	buf, err := d.NewBuffer(BufferDesc{Size: 16, Usage: UsageVertex})
	if err != nil || buf == nil {
		t.Fatalf("NewBuffer = %v, %v; want a buffer and nil", buf, err)
	}
	buf.Close()
	tex, err := d.NewTexture(TextureDesc{Width: 1, Height: 1, Format: FormatRGBA8, Usage: UsageSampled})
	if err != nil || tex == nil {
		t.Fatalf("NewTexture = %v, %v; want a texture and nil", tex, err)
	}
	tex.Close()
	pipe, err := d.NewPipeline(validPipeline())
	if err != nil || pipe == nil {
		t.Fatalf("NewPipeline = %v, %v; want a pipeline and nil", pipe, err)
	}
	pipe.Close()
	if err := d.Draw(validDrawCall()); err != nil {
		t.Fatalf("Draw = %v, want nil", err)
	}
	if err := d.CopyTexture(validCopy()); err != nil {
		t.Fatalf("CopyTexture = %v, want nil", err)
	}
	d.Close()
}

// TestFormatSize tests the byte size of every format.
func TestFormatSize(t *testing.T) {
	tests := []struct {
		name string
		f    Format
		want int
	}{
		{"unknown", FormatUnknown, 0},
		{"rgba8", FormatRGBA8, 4},
		{"bgra8", FormatBGRA8, 4},
		{"rgbx8", FormatRGBX8, 4},
		{"bgrx8", FormatBGRX8, 4},
		{"r32f", FormatR32F, 4},
		{"rg32f", FormatRG32F, 8},
		{"rgb32f", FormatRGB32F, 12},
		{"rgba32f", FormatRGBA32F, 16},
		{"rgba8 vertex", FormatRGBA8Vertex, 4},
		{"rg16 uint", FormatRG16Uint, 4},
		{"r8", FormatR8, 1},
		{"rgba16f", FormatRGBA16F, 8},
		{"d24s8", FormatD24S8, 4},
		{"invalid 255", Format(255), 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.f.Size(); got != tc.want {
				t.Errorf("Format(%d).Size() = %d, want %d", tc.f, got, tc.want)
			}
		})
	}
}

// TestFormatClasses tests which formats are color formats and vertex formats.
func TestFormatClasses(t *testing.T) {
	tests := []struct {
		name   string
		f      Format
		color  bool
		vertex bool
		depth  bool
	}{
		{"unknown", FormatUnknown, false, false, false},
		{"rgba8", FormatRGBA8, true, false, false},
		{"bgra8", FormatBGRA8, true, false, false},
		{"rgbx8", FormatRGBX8, true, false, false},
		{"bgrx8", FormatBGRX8, true, false, false},
		{"r32f", FormatR32F, false, true, false},
		{"rg32f", FormatRG32F, false, true, false},
		{"rgb32f", FormatRGB32F, false, true, false},
		{"rgba32f", FormatRGBA32F, false, true, false},
		{"rgba8 vertex", FormatRGBA8Vertex, false, true, false},
		{"rg16 uint", FormatRG16Uint, false, true, false},
		{"r8", FormatR8, true, false, false},
		{"rgba16f", FormatRGBA16F, true, false, false},
		{"d24s8", FormatD24S8, false, false, true},
		{"invalid 255", Format(255), false, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.f.Color(); got != tc.color {
				t.Errorf("Format(%d).Color() = %v, want %v", tc.f, got, tc.color)
			}
			if got := tc.f.Vertex(); got != tc.vertex {
				t.Errorf("Format(%d).Vertex() = %v, want %v", tc.f, got, tc.vertex)
			}
			if got := tc.f.Depth(); got != tc.depth {
				t.Errorf("Format(%d).Depth() = %v, want %v", tc.f, got, tc.depth)
			}
		})
	}
}

func TestBufferDescValidate(t *testing.T) {
	runEditCases(t, BufferDesc{Size: 1024, Usage: UsageVertex}, []editCase[BufferDesc]{
		{name: "base"},
		{name: "size smallest", edit: func(d *BufferDesc) { d.Size = 1 }},
		{name: "size largest", edit: func(d *BufferDesc) { d.Size = 268435456 }},
		{name: "size zero", edit: func(d *BufferDesc) { d.Size = 0 }, field: "BufferDesc.Size"},
		{name: "size above largest", edit: func(d *BufferDesc) { d.Size = 268435457 }, field: "BufferDesc.Size"},
		{name: "size negative", edit: func(d *BufferDesc) { d.Size = -1 }, field: "BufferDesc.Size"},
		{name: "usage smallest vertex", edit: func(d *BufferDesc) { d.Usage = UsageVertex }},
		{name: "usage largest all buffer bits", edit: func(d *BufferDesc) { d.Usage = UsageVertex | UsageIndex | UsageConstant }},
		{name: "usage zero", edit: func(d *BufferDesc) { d.Usage = 0 }, field: "BufferDesc.Usage"},
		{name: "usage render target", edit: func(d *BufferDesc) { d.Usage = UsageRenderTarget }, field: "BufferDesc.Usage"},
		{name: "usage sampled", edit: func(d *BufferDesc) { d.Usage = UsageSampled }, field: "BufferDesc.Usage"},
		{name: "usage bit above sampled", edit: func(d *BufferDesc) { d.Usage = 0x20 }, field: "BufferDesc.Usage"},
		{name: "usage top bit", edit: func(d *BufferDesc) { d.Usage = 0x80 }, field: "BufferDesc.Usage"},
	})
}

func TestTextureDescValidate(t *testing.T) {
	runEditCases(t, TextureDesc{Width: 64, Height: 64, Format: FormatRGBA8, Usage: UsageSampled}, []editCase[TextureDesc]{
		{name: "base"},
		{name: "width smallest", edit: func(d *TextureDesc) { d.Width = 1 }},
		{name: "width largest", edit: func(d *TextureDesc) { d.Width = 8192 }},
		{name: "width zero", edit: func(d *TextureDesc) { d.Width = 0 }, field: "TextureDesc.Width"},
		{name: "width above largest", edit: func(d *TextureDesc) { d.Width = 8193 }, field: "TextureDesc.Width"},
		{name: "width negative", edit: func(d *TextureDesc) { d.Width = -1 }, field: "TextureDesc.Width"},
		{name: "height smallest", edit: func(d *TextureDesc) { d.Height = 1 }},
		{name: "height largest", edit: func(d *TextureDesc) { d.Height = 8192 }},
		{name: "height zero", edit: func(d *TextureDesc) { d.Height = 0 }, field: "TextureDesc.Height"},
		{name: "height above largest", edit: func(d *TextureDesc) { d.Height = 8193 }, field: "TextureDesc.Height"},
		{name: "height negative", edit: func(d *TextureDesc) { d.Height = -1 }, field: "TextureDesc.Height"},
		{name: "format bgra8", edit: func(d *TextureDesc) { d.Format = FormatBGRA8 }},
		{name: "format rgbx8", edit: func(d *TextureDesc) { d.Format = FormatRGBX8 }},
		{name: "format bgrx8", edit: func(d *TextureDesc) { d.Format = FormatBGRX8 }},
		{name: "format r8", edit: func(d *TextureDesc) { d.Format = FormatR8 }},
		{name: "format rgba16f", edit: func(d *TextureDesc) { d.Format = FormatRGBA16F }},
		{name: "format r32f", edit: func(d *TextureDesc) { d.Format = FormatR32F }, field: "TextureDesc.Format"},
		{name: "format rgba8 vertex", edit: func(d *TextureDesc) { d.Format = FormatRGBA8Vertex }, field: "TextureDesc.Format"},
		{name: "format unknown", edit: func(d *TextureDesc) { d.Format = FormatUnknown }, field: "TextureDesc.Format"},
		{name: "format 255", edit: func(d *TextureDesc) { d.Format = Format(255) }, field: "TextureDesc.Format"},
		{name: "usage render target", edit: func(d *TextureDesc) { d.Usage = UsageRenderTarget }},
		{name: "usage both allowed bits", edit: func(d *TextureDesc) { d.Usage = UsageRenderTarget | UsageSampled }},
		{name: "usage zero", edit: func(d *TextureDesc) { d.Usage = 0 }, field: "TextureDesc.Usage"},
		{name: "usage vertex", edit: func(d *TextureDesc) { d.Usage = UsageVertex }, field: "TextureDesc.Usage"},
		{name: "usage index", edit: func(d *TextureDesc) { d.Usage = UsageIndex }, field: "TextureDesc.Usage"},
		{name: "usage constant", edit: func(d *TextureDesc) { d.Usage = UsageConstant }, field: "TextureDesc.Usage"},
		{name: "usage depth stencil of a color format", edit: func(d *TextureDesc) { d.Usage = UsageDepthStencil }, field: "TextureDesc.Usage"},
		{name: "usage bit above depth stencil", edit: func(d *TextureDesc) { d.Usage = 0x40 }, field: "TextureDesc.Usage"},
		{name: "usage top bit", edit: func(d *TextureDesc) { d.Usage = 0x80 }, field: "TextureDesc.Usage"},
	})
}

// TestTextureDescDepth tests the usages of the depth format. A depth texture is a depth target, a
// sampled texture, or both. It is never a color target.
func TestTextureDescDepth(t *testing.T) {
	runEditCases(t, TextureDesc{Width: 64, Height: 64, Format: FormatD24S8, Usage: UsageDepthStencil}, []editCase[TextureDesc]{
		{name: "base"},
		{name: "depth and sampled", edit: func(d *TextureDesc) { d.Usage = UsageDepthStencil | UsageSampled }},
		{name: "sampled only", edit: func(d *TextureDesc) { d.Usage = UsageSampled }},
		{name: "render target", edit: func(d *TextureDesc) { d.Usage = UsageRenderTarget }, field: "TextureDesc.Usage"},
		{name: "render target and depth", edit: func(d *TextureDesc) { d.Usage = UsageRenderTarget | UsageDepthStencil }, field: "TextureDesc.Usage"},
		{name: "vertex", edit: func(d *TextureDesc) { d.Usage = UsageVertex }, field: "TextureDesc.Usage"},
		{name: "usage zero", edit: func(d *TextureDesc) { d.Usage = 0 }, field: "TextureDesc.Usage"},
		{name: "largest", edit: func(d *TextureDesc) { d.Width = 8192; d.Height = 8192 }},
		{name: "width above largest", edit: func(d *TextureDesc) { d.Width = 8193 }, field: "TextureDesc.Width"},
	})
}

// validDepthStencil returns a state with both tests on that passes Validate.
func validDepthStencil() DepthStencil {
	face := StencilFace{Func: CompareAlways, FailOp: StencilKeep, DepthFailOp: StencilKeep, PassOp: StencilReplace}
	return DepthStencil{
		DepthTest: true, DepthWrite: true, DepthFunc: CompareLess,
		StencilTest: true, Front: face, Back: face, ReadMask: 0xff, WriteMask: 0xff, StencilRef: 0x5a,
	}
}

func TestDepthStencilValidate(t *testing.T) {
	runEditCases(t, validDepthStencil(), []editCase[DepthStencil]{
		{name: "base"},
		{name: "zero", edit: func(d *DepthStencil) { *d = DepthStencil{} }},
		{name: "depth func never", edit: func(d *DepthStencil) { d.DepthFunc = CompareNever }},
		{name: "depth func always", edit: func(d *DepthStencil) { d.DepthFunc = CompareAlways }},
		{name: "depth func 8", edit: func(d *DepthStencil) { d.DepthFunc = 8 }, field: "DepthStencil.DepthFunc"},
		{name: "depth func 8 with the test off", edit: func(d *DepthStencil) { d.DepthTest = false; d.DepthFunc = 8 }, field: "DepthStencil.DepthFunc"},
		{name: "front func 8", edit: func(d *DepthStencil) { d.Front.Func = 8 }, field: "DepthStencil.Front.Func"},
		{name: "back func 8", edit: func(d *DepthStencil) { d.Back.Func = 8 }, field: "DepthStencil.Back.Func"},
		{name: "front fail op invert", edit: func(d *DepthStencil) { d.Front.FailOp = StencilInvert }},
		{name: "front fail op 8", edit: func(d *DepthStencil) { d.Front.FailOp = 8 }, field: "DepthStencil.Front.FailOp"},
		{name: "front depth fail op 8", edit: func(d *DepthStencil) { d.Front.DepthFailOp = 8 }, field: "DepthStencil.Front.DepthFailOp"},
		{name: "front pass op 8", edit: func(d *DepthStencil) { d.Front.PassOp = 8 }, field: "DepthStencil.Front.PassOp"},
		{name: "back fail op 8", edit: func(d *DepthStencil) { d.Back.FailOp = 8 }, field: "DepthStencil.Back.FailOp"},
		{name: "back depth fail op 8", edit: func(d *DepthStencil) { d.Back.DepthFailOp = 8 }, field: "DepthStencil.Back.DepthFailOp"},
		{name: "back pass op 8", edit: func(d *DepthStencil) { d.Back.PassOp = 8 }, field: "DepthStencil.Back.PassOp"},
	})
}

func TestDepthStencilClearValidate(t *testing.T) {
	runEditCases(t, DepthStencilClear{Depth: true, Stencil: true, Z: 0.25, S: 0x5a}, []editCase[DepthStencilClear]{
		{name: "base"},
		{name: "depth only", edit: func(c *DepthStencilClear) { c.Stencil = false }},
		{name: "stencil only", edit: func(c *DepthStencilClear) { c.Depth = false }},
		{name: "z smallest", edit: func(c *DepthStencilClear) { c.Z = 0 }},
		{name: "z largest", edit: func(c *DepthStencilClear) { c.Z = 1 }},
		{name: "no part", edit: func(c *DepthStencilClear) { c.Depth = false; c.Stencil = false }, field: "DepthStencilClear"},
		{name: "z negative", edit: func(c *DepthStencilClear) { c.Z = -0.25 }, field: "DepthStencilClear.Z"},
		{name: "z above 1", edit: func(c *DepthStencilClear) { c.Z = 1.5 }, field: "DepthStencilClear.Z"},
		{name: "z NaN", edit: func(c *DepthStencilClear) { c.Z = float32(math.NaN()) }, field: "DepthStencilClear.Z"},
		{name: "z NaN without the depth part", edit: func(c *DepthStencilClear) { c.Depth = false; c.Z = float32(math.NaN()) }, field: "DepthStencilClear.Z"},
	})
}

// TestTextureDescMaxBytes tests the 256 MiB limit at its largest accepted size.
func TestTextureDescMaxBytes(t *testing.T) {
	// 8192 x 8192 x 4 is exactly 268435456 bytes.
	for _, f := range []Format{FormatRGBA8, FormatBGRX8} {
		d := TextureDesc{Width: 8192, Height: 8192, Format: f, Usage: UsageSampled}
		expectError(t, d.Validate(), "")
	}
	d := TextureDesc{Width: 8192, Height: 8193, Format: FormatRGBA8, Usage: UsageSampled}
	expectError(t, d.Validate(), "TextureDesc.Height")
}

// TestTextureDescFormatBytes tests the 256 MiB limit with the bytes of each format.
func TestTextureDescFormatBytes(t *testing.T) {
	// 8192 x 4096 x 8 is exactly 268435456 bytes.
	half := TextureDesc{Width: 8192, Height: 4096, Format: FormatRGBA16F, Usage: UsageSampled}
	expectError(t, half.Validate(), "")
	half.Height = 4097
	expectError(t, half.Validate(), "TextureDesc.Width*Height*8")
	r8 := TextureDesc{Width: 8192, Height: 8192, Format: FormatR8, Usage: UsageSampled}
	expectError(t, r8.Validate(), "")
}

// validSampler returns a sampler that passes Validate.
func validSampler() SamplerDesc {
	return SamplerDesc{MaxLOD: 1000}
}

func TestSamplerDescValidate(t *testing.T) {
	nan := float32(math.NaN())
	inf := float32(math.Inf(1))
	runEditCases(t, validSampler(), []editCase[SamplerDesc]{
		{name: "base"},
		{name: "wrap s clamp to border", edit: func(s *SamplerDesc) { s.WrapS = WrapClampToBorder }},
		{name: "wrap t mirror repeat", edit: func(s *SamplerDesc) { s.WrapT = WrapMirrorRepeat }},
		{name: "wrap r clamp to edge", edit: func(s *SamplerDesc) { s.WrapR = WrapClampToEdge }},
		{name: "wrap s above largest", edit: func(s *SamplerDesc) { s.WrapS = WrapMirrorRepeat + 1 }, field: "SamplerDesc.WrapS"},
		{name: "wrap t above largest", edit: func(s *SamplerDesc) { s.WrapT = 255 }, field: "SamplerDesc.WrapT"},
		{name: "wrap r above largest", edit: func(s *SamplerDesc) { s.WrapR = 4 }, field: "SamplerDesc.WrapR"},
		{name: "all filters linear", edit: func(s *SamplerDesc) {
			s.MinFilter, s.MagFilter, s.MipFilter = FilterLinear, FilterLinear, FilterLinear
		}},
		{name: "min filter above linear", edit: func(s *SamplerDesc) { s.MinFilter = 2 }, field: "SamplerDesc.MinFilter"},
		{name: "mag filter above linear", edit: func(s *SamplerDesc) { s.MagFilter = 2 }, field: "SamplerDesc.MagFilter"},
		{name: "mip filter above linear", edit: func(s *SamplerDesc) { s.MipFilter = 2 }, field: "SamplerDesc.MipFilter"},
		{name: "lod bias smallest", edit: func(s *SamplerDesc) { s.LODBias = -16 }},
		{name: "lod bias largest", edit: func(s *SamplerDesc) { s.LODBias = 15.99 }},
		{name: "lod bias below smallest", edit: func(s *SamplerDesc) { s.LODBias = -16.01 }, field: "SamplerDesc.LODBias"},
		{name: "lod bias 16", edit: func(s *SamplerDesc) { s.LODBias = 16 }, field: "SamplerDesc.LODBias"},
		{name: "lod bias nan", edit: func(s *SamplerDesc) { s.LODBias = nan }, field: "SamplerDesc.LODBias"},
		{name: "min lod equal to max lod", edit: func(s *SamplerDesc) { s.MinLOD, s.MaxLOD = 2, 2 }},
		{name: "min lod above max lod", edit: func(s *SamplerDesc) { s.MinLOD, s.MaxLOD = 3, 2 }, field: "SamplerDesc.MinLOD"},
		{name: "min lod nan", edit: func(s *SamplerDesc) { s.MinLOD = nan }, field: "SamplerDesc.MinLOD"},
		{name: "max lod infinite", edit: func(s *SamplerDesc) { s.MaxLOD = inf }, field: "SamplerDesc.MaxLOD"},
		{name: "border color", edit: func(s *SamplerDesc) { s.Border = [4]float32{0.25, 0.5, 0.75, 1} }},
		{name: "border nan", edit: func(s *SamplerDesc) { s.Border[2] = nan }, field: "SamplerDesc.Border"},
	})
}

// sampledTexture is a texture that differs from the fakeTexture target of validDrawCall.
type sampledTexture struct{ fakeTexture }

// withTextures returns an edit that binds n vertex and fragment textures with valid samplers.
func withTextures(n int) func(*DrawCall) {
	return func(c *DrawCall) {
		c.VSTextures = make([]TextureBinding, n)
		c.FSTextures = make([]TextureBinding, n)
		for i := range n {
			c.VSTextures[i] = TextureBinding{Texture: sampledTexture{}, Sampler: validSampler()}
			c.FSTextures[i] = TextureBinding{Texture: sampledTexture{}, Sampler: validSampler()}
		}
	}
}

func TestDrawCallTextures(t *testing.T) {
	runEditCases(t, validDrawCall(), []editCase[DrawCall]{
		{name: "one texture each stage", edit: withTextures(1)},
		{name: "sixteen textures each stage", edit: withTextures(16)},
		{name: "seventeen vertex textures", edit: func(c *DrawCall) {
			withTextures(16)(c)
			c.VSTextures = append(c.VSTextures, TextureBinding{})
		}, field: "DrawCall.VSTextures"},
		{name: "seventeen fragment textures", edit: func(c *DrawCall) {
			withTextures(16)(c)
			c.FSTextures = append(c.FSTextures, TextureBinding{})
		}, field: "DrawCall.FSTextures"},
		{name: "empty slot", edit: func(c *DrawCall) {
			c.FSTextures = []TextureBinding{{}, {Texture: sampledTexture{}, Sampler: validSampler()}}
		}},
		{name: "empty slot with a bad sampler", edit: func(c *DrawCall) {
			c.FSTextures = []TextureBinding{{Sampler: SamplerDesc{WrapS: 9}}}
		}},
		{name: "bad sampler", edit: func(c *DrawCall) {
			c.FSTextures = []TextureBinding{{Texture: sampledTexture{}, Sampler: SamplerDesc{WrapS: 9}}}
		}, field: "DrawCall.FSTextures[0].Sampler: gpu3d: SamplerDesc.WrapS"},
		{name: "bad vertex sampler", edit: func(c *DrawCall) {
			c.VSTextures = []TextureBinding{{}, {Texture: sampledTexture{}, Sampler: SamplerDesc{MinLOD: 2, MaxLOD: 1}}}
		}, field: "DrawCall.VSTextures[1].Sampler: gpu3d: SamplerDesc.MinLOD"},
	})
}

func TestAttributeValidate(t *testing.T) {
	runEditCases(t, Attribute{Slot: 0, Buffer: 0, Offset: 0, Format: FormatRGB32F}, []editCase[Attribute]{
		{name: "base"},
		{name: "slot largest", edit: func(a *Attribute) { a.Slot = 15 }},
		{name: "slot above largest", edit: func(a *Attribute) { a.Slot = 16 }, field: "Attribute.Slot"},
		{name: "slot negative", edit: func(a *Attribute) { a.Slot = -1 }, field: "Attribute.Slot"},
		{name: "buffer largest", edit: func(a *Attribute) { a.Buffer = 15 }},
		{name: "buffer above largest", edit: func(a *Attribute) { a.Buffer = 16 }, field: "Attribute.Buffer"},
		{name: "buffer negative", edit: func(a *Attribute) { a.Buffer = -1 }, field: "Attribute.Buffer"},
		{name: "offset largest", edit: func(a *Attribute) { a.Offset = 2044 }},
		{name: "offset not aligned", edit: func(a *Attribute) { a.Offset = 2 }, field: "Attribute.Offset"},
		{name: "offset above largest", edit: func(a *Attribute) { a.Offset = 2048 }, field: "Attribute.Offset"},
		{name: "offset negative", edit: func(a *Attribute) { a.Offset = -1 }, field: "Attribute.Offset"},
		{name: "format r32f", edit: func(a *Attribute) { a.Format = FormatR32F }},
		{name: "format rg32f", edit: func(a *Attribute) { a.Format = FormatRG32F }},
		{name: "format rgba32f", edit: func(a *Attribute) { a.Format = FormatRGBA32F }},
		{name: "format rgba8 vertex", edit: func(a *Attribute) { a.Format = FormatRGBA8Vertex }},
		{name: "format rg16 uint", edit: func(a *Attribute) { a.Format = FormatRG16Uint }},
		{name: "format rgba8 is a color format", edit: func(a *Attribute) { a.Format = FormatRGBA8 }, field: "Attribute.Format"},
		{name: "divisor one", edit: func(a *Attribute) { a.Divisor = 1 }},
		{name: "divisor largest", edit: func(a *Attribute) { a.Divisor = 65536 }},
		{name: "divisor above largest", edit: func(a *Attribute) { a.Divisor = 65537 }, field: "Attribute.Divisor"},
		{name: "divisor negative", edit: func(a *Attribute) { a.Divisor = -1 }, field: "Attribute.Divisor"},
		{name: "format unknown", edit: func(a *Attribute) { a.Format = FormatUnknown }, field: "Attribute.Format"},
		{name: "format 255", edit: func(a *Attribute) { a.Format = Format(255) }, field: "Attribute.Format"},
	})
}

func TestBlendValidate(t *testing.T) {
	base := Blend{Enable: true, SrcRGB: 1, DstRGB: 0x11, OpRGB: 0, SrcA: 1, DstA: 0x11, OpA: 0, WriteMask: 15}
	cases := []editCase[Blend]{{name: "base"}}
	for _, f := range blendFactorFields {
		name := strings.TrimPrefix(f.field, "Blend.")
		cases = append(cases,
			editCase[Blend]{name: name + " smallest ONE", edit: setTo(f.set, 1)},
			editCase[Blend]{name: name + " largest INV_CONST_ALPHA", edit: setTo(f.set, 0x18)},
			editCase[Blend]{name: name + " zero", edit: setTo(f.set, 0), field: f.field},
			editCase[Blend]{name: name + " gap 0x16", edit: setTo(f.set, 0x16), field: f.field},
			editCase[Blend]{name: name + " above largest", edit: setTo(f.set, 0x1b), field: f.field},
		)
	}
	cases = append(cases,
		editCase[Blend]{name: "OpRGB smallest ADD", edit: func(b *Blend) { b.OpRGB = 0 }},
		editCase[Blend]{name: "OpRGB largest MAX", edit: func(b *Blend) { b.OpRGB = 4 }},
		editCase[Blend]{name: "OpRGB above largest", edit: func(b *Blend) { b.OpRGB = 5 }, field: "Blend.OpRGB"},
		editCase[Blend]{name: "OpA smallest ADD", edit: func(b *Blend) { b.OpA = 0 }},
		editCase[Blend]{name: "OpA largest MAX", edit: func(b *Blend) { b.OpA = 4 }},
		editCase[Blend]{name: "OpA above largest", edit: func(b *Blend) { b.OpA = 5 }, field: "Blend.OpA"},
		editCase[Blend]{name: "write mask smallest", edit: func(b *Blend) { b.WriteMask = 0 }},
		editCase[Blend]{name: "write mask largest", edit: func(b *Blend) { b.WriteMask = 15 }},
		editCase[Blend]{name: "write mask above largest", edit: func(b *Blend) { b.WriteMask = 16 }, field: "Blend.WriteMask"},
		editCase[Blend]{name: "disabled reads no factor or operation", edit: func(b *Blend) {
			*b = Blend{Enable: false, SrcRGB: 9, DstRGB: 0x16, OpRGB: 200, SrcA: 10, DstA: 0, OpA: 9, WriteMask: 15}
		}},
		editCase[Blend]{name: "disabled write mask above largest", edit: func(b *Blend) { *b = Blend{WriteMask: 16} }, field: "Blend.WriteMask"},
	)
	runEditCases(t, base, cases)
}

// TestBlendTwoSourceFactors tests that each two-source factor names its field.
func TestBlendTwoSourceFactors(t *testing.T) {
	values := []struct {
		name  string
		value uint8
	}{
		{"SRC1_COLOR", 9},
		{"SRC1_ALPHA", 10},
		{"INV_SRC1_COLOR", 0x19},
		{"INV_SRC1_ALPHA", 0x1a},
	}
	for _, f := range blendFactorFields {
		for _, v := range values {
			t.Run(strings.TrimPrefix(f.field, "Blend.")+" "+v.name, func(t *testing.T) {
				b := Blend{Enable: true, SrcRGB: 1, DstRGB: 1, SrcA: 1, DstA: 1, WriteMask: 15}
				f.set(&b, v.value)
				expectError(t, b.Validate(), f.field)
			})
		}
	}
}

// TestBlendNumbers tests the virgl numbers of the blend factors and operations.
// Each name is the name of the Gallium enum, and each number is the one of the virgl protocol.
func TestBlendNumbers(t *testing.T) {
	factors := []struct {
		name   string
		value  uint8
		accept bool
	}{
		{"PIPE_BLENDFACTOR_ONE", 1, true},
		{"PIPE_BLENDFACTOR_SRC_COLOR", 2, true},
		{"PIPE_BLENDFACTOR_SRC_ALPHA", 3, true},
		{"PIPE_BLENDFACTOR_DST_ALPHA", 4, true},
		{"PIPE_BLENDFACTOR_DST_COLOR", 5, true},
		{"PIPE_BLENDFACTOR_SRC_ALPHA_SATURATE", 6, true},
		{"PIPE_BLENDFACTOR_CONST_COLOR", 7, true},
		{"PIPE_BLENDFACTOR_CONST_ALPHA", 8, true},
		{"PIPE_BLENDFACTOR_SRC1_COLOR", 9, false},
		{"PIPE_BLENDFACTOR_SRC1_ALPHA", 10, false},
		{"PIPE_BLENDFACTOR_ZERO", 0x11, true},
		{"PIPE_BLENDFACTOR_INV_SRC_COLOR", 0x12, true},
		{"PIPE_BLENDFACTOR_INV_SRC_ALPHA", 0x13, true},
		{"PIPE_BLENDFACTOR_INV_DST_ALPHA", 0x14, true},
		{"PIPE_BLENDFACTOR_INV_DST_COLOR", 0x15, true},
		{"PIPE_BLENDFACTOR_INV_CONST_COLOR", 0x17, true},
		{"PIPE_BLENDFACTOR_INV_CONST_ALPHA", 0x18, true},
		{"PIPE_BLENDFACTOR_INV_SRC1_COLOR", 0x19, false},
		{"PIPE_BLENDFACTOR_INV_SRC1_ALPHA", 0x1a, false},
	}
	for _, f := range factors {
		t.Run(f.name, func(t *testing.T) {
			b := Blend{Enable: true, SrcRGB: f.value, DstRGB: 1, SrcA: 1, DstA: 1, WriteMask: 15}
			field := ""
			if !f.accept {
				field = "Blend.SrcRGB"
			}
			expectError(t, b.Validate(), field)
		})
	}

	ops := []struct {
		name  string
		value uint8
	}{
		{"PIPE_BLEND_ADD", 0},
		{"PIPE_BLEND_SUBTRACT", 1},
		{"PIPE_BLEND_REVERSE_SUBTRACT", 2},
		{"PIPE_BLEND_MIN", 3},
		{"PIPE_BLEND_MAX", 4},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			b := Blend{Enable: true, SrcRGB: 1, DstRGB: 1, OpRGB: op.value, SrcA: 1, DstA: 1, OpA: op.value, WriteMask: 15}
			expectError(t, b.Validate(), "")
		})
	}
}

func TestPipelineDescValidate(t *testing.T) {
	runEditCases(t, validPipeline(), []editCase[PipelineDesc]{
		{name: "base"},
		{name: "vertex hlsl one byte", edit: func(p *PipelineDesc) { p.VertexSource = "v" }},
		{name: "vertex hlsl 256 KiB", edit: func(p *PipelineDesc) { p.VertexSource = strings.Repeat("v", 262144) }},
		{name: "vertex hlsl 256 KiB plus one byte", edit: func(p *PipelineDesc) { p.VertexSource = strings.Repeat("v", 262145) }, field: "PipelineDesc.VertexSource"},
		{name: "vertex hlsl 1 MiB", edit: func(p *PipelineDesc) { p.VertexSource = strings.Repeat("v", 1<<20) }, field: "PipelineDesc.VertexSource"},
		{name: "vertex hlsl empty", edit: func(p *PipelineDesc) { p.VertexSource = "" }, field: "PipelineDesc.VertexSource"},
		{name: "fragment hlsl one byte", edit: func(p *PipelineDesc) { p.FragmentSource = "f" }},
		{name: "fragment hlsl 256 KiB", edit: func(p *PipelineDesc) { p.FragmentSource = strings.Repeat("f", 262144) }},
		{name: "fragment hlsl 256 KiB plus one byte", edit: func(p *PipelineDesc) { p.FragmentSource = strings.Repeat("f", 262145) }, field: "PipelineDesc.FragmentSource"},
		{name: "fragment hlsl empty", edit: func(p *PipelineDesc) { p.FragmentSource = "" }, field: "PipelineDesc.FragmentSource"},
		{name: "vertex entry one byte", edit: func(p *PipelineDesc) { p.VertexEntry = "v" }},
		{name: "vertex entry empty", edit: func(p *PipelineDesc) { p.VertexEntry = "" }, field: "PipelineDesc.VertexEntry"},
		{name: "fragment entry one byte", edit: func(p *PipelineDesc) { p.FragmentEntry = "f" }},
		{name: "fragment entry empty", edit: func(p *PipelineDesc) { p.FragmentEntry = "" }, field: "PipelineDesc.FragmentEntry"},
		{name: "vertex entry 64 bytes", edit: func(p *PipelineDesc) { p.VertexEntry = strings.Repeat("v", 64) }},
		{name: "vertex entry 65 bytes", edit: func(p *PipelineDesc) { p.VertexEntry = strings.Repeat("v", 65) }, field: "PipelineDesc.VertexEntry"},
		{name: "vertex entry starts with underscore", edit: func(p *PipelineDesc) { p.VertexEntry = "_main" }},
		{name: "vertex entry digit inside", edit: func(p *PipelineDesc) { p.VertexEntry = "main_2" }},
		{name: "vertex entry starts with digit", edit: func(p *PipelineDesc) { p.VertexEntry = "2main" }, field: "PipelineDesc.VertexEntry"},
		{name: "vertex entry with hyphen", edit: func(p *PipelineDesc) { p.VertexEntry = "ma-in" }, field: "PipelineDesc.VertexEntry"},
		{name: "vertex entry with space", edit: func(p *PipelineDesc) { p.VertexEntry = "ma in" }, field: "PipelineDesc.VertexEntry"},
		{name: "vertex entry with NUL", edit: func(p *PipelineDesc) { p.VertexEntry = "main\x00" }, field: "PipelineDesc.VertexEntry"},
		{name: "vertex entry with non-ASCII", edit: func(p *PipelineDesc) { p.VertexEntry = "maäin" }, field: "PipelineDesc.VertexEntry"},
		{name: "fragment entry with NUL", edit: func(p *PipelineDesc) { p.FragmentEntry = "fs\x00" }, field: "PipelineDesc.FragmentEntry"},
		{name: "fragment entry starts with digit", edit: func(p *PipelineDesc) { p.FragmentEntry = "1fs" }, field: "PipelineDesc.FragmentEntry"},
		{name: "no attributes", edit: func(p *PipelineDesc) { p.Attributes = nil }},
		{name: "sixteen attributes", edit: func(p *PipelineDesc) { p.Attributes = manyAttributes(16) }},
		{name: "seventeen attributes", edit: func(p *PipelineDesc) { p.Attributes = manyAttributes(17) }, field: "PipelineDesc.Attributes"},
		{name: "attribute slot above largest", edit: func(p *PipelineDesc) {
			p.Attributes = []Attribute{{Slot: 16, Format: FormatRGB32F}}
		}, field: "Attribute.Slot"},
		{name: "attribute format invalid", edit: func(p *PipelineDesc) {
			p.Attributes = []Attribute{{Format: FormatRGBA8}}
		}, field: "Attribute.Format"},
		{name: "blend two-source factor", edit: func(p *PipelineDesc) {
			p.Blend = Blend{Enable: true, SrcRGB: 9, DstRGB: 1, SrcA: 1, DstA: 1}
		}, field: "Blend.SrcRGB"},
		{name: "cull face none", edit: func(p *PipelineDesc) { p.CullFace = 0 }},
		{name: "cull face front", edit: func(p *PipelineDesc) { p.CullFace = 1 }},
		{name: "cull face back", edit: func(p *PipelineDesc) { p.CullFace = 2 }},
		{name: "cull face above back", edit: func(p *PipelineDesc) { p.CullFace = 3 }, field: "PipelineDesc.CullFace"},
		{name: "topology triangles", edit: func(p *PipelineDesc) { p.Topology = TopologyTriangles }},
		{name: "topology lines", edit: func(p *PipelineDesc) { p.Topology = TopologyLines }},
		{name: "topology points", edit: func(p *PipelineDesc) { p.Topology = TopologyPoints }},
		{name: "topology above points", edit: func(p *PipelineDesc) { p.Topology = TopologyPoints + 1 }, field: "PipelineDesc.Topology"},
		{name: "topology below triangles", edit: func(p *PipelineDesc) { p.Topology = -1 }, field: "PipelineDesc.Topology"},
		{name: "static stride 4", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[0] = true, 4 }},
		{name: "static stride 2048 of the last buffer", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[15] = true, 2048 }},
		{name: "static stride of a buffer without an attribute", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[7] = true, 12 }},
		{name: "static stride 2052", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[0] = true, 2052 }, field: "PipelineDesc.StaticStrides[0]"},
		{name: "static stride 6", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[3] = true, 6 }, field: "PipelineDesc.StaticStrides[3]"},
		{name: "static stride 1", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[15] = true, 1 }, field: "PipelineDesc.StaticStrides[15]"},
		{name: "static stride below 0", edit: func(p *PipelineDesc) { p.StaticStrideMode, p.StaticStrides[2] = true, -4 }, field: "PipelineDesc.StaticStrides[2]"},
		// The mode makes a stride of 0 a stride of the pipeline, so the mode alone is valid. A stride without
		// the mode has no reader, and a caller that sets it forgot the mode.
		{name: "static stride mode with each stride 0", edit: func(p *PipelineDesc) { p.StaticStrideMode = true }},
		{name: "static stride 4 without the mode", edit: func(p *PipelineDesc) { p.StaticStrides[0] = 4 }, field: "PipelineDesc.StaticStrides[0] is 4 without PipelineDesc.StaticStrideMode"},
		{name: "static stride 2048 of the last buffer without the mode", edit: func(p *PipelineDesc) { p.StaticStrides[15] = 2048 }, field: "PipelineDesc.StaticStrides[15]"},
	})
}

// spirvSource returns n bytes that start with the magic number of SPIR-V in little-endian order.
func spirvSource(n int) string {
	return "\x03\x02\x23\x07" + strings.Repeat("\x00", n-4)
}

// TestPipelineDescSPIRVSize tests the limit of a SPIR-V module, which is MaxSPIRVBytes and not the limit of
// a text. A source is a module when it starts with the magic number in little-endian order, so a text of
// the same size keeps the limit of a text. An error holds no byte of the source.
func TestPipelineDescSPIRVSize(t *testing.T) {
	if MaxSPIRVBytes != 1<<20 || MaxShaderBytes != 256<<10 {
		t.Fatalf("MaxSPIRVBytes %d and MaxShaderBytes %d, want 1 MiB and 256 KiB", MaxSPIRVBytes, MaxShaderBytes)
	}
	bigEndian := "\x07\x23\x02\x03" + strings.Repeat("\x00", MaxShaderBytes)
	for _, c := range []struct {
		name   string
		source string
		ok     bool
	}{
		{"module of 20 bytes", spirvSource(20), true},
		{"only the magic number", spirvSource(4), true},
		{"module of 256 KiB plus one word", spirvSource(MaxShaderBytes + 4), true},
		{"module of 1 MiB", spirvSource(MaxSPIRVBytes), true},
		{"module of 1 MiB plus one byte", spirvSource(MaxSPIRVBytes + 1), false},
		{"module of 2 MiB", spirvSource(2 * MaxSPIRVBytes), false},
		{"text of 256 KiB", strings.Repeat("v", MaxShaderBytes), true},
		{"text of 256 KiB plus one byte", strings.Repeat("v", MaxShaderBytes+1), false},
		{"magic number in big-endian order above 256 KiB", bigEndian, false},
		{"three bytes of the magic number above 256 KiB", "\x03\x02\x23" + strings.Repeat("v", MaxShaderBytes), false},
	} {
		for _, stage := range []string{"PipelineDesc.VertexSource", "PipelineDesc.FragmentSource"} {
			p := validPipeline()
			if stage == "PipelineDesc.VertexSource" {
				p.VertexSource = c.source
			} else {
				p.FragmentSource = c.source
			}
			err := p.Validate()
			if c.ok {
				if err != nil {
					t.Errorf("%s in %s: %v", c.name, stage, err)
				}
				continue
			}
			expectError(t, err, stage)
			if err != nil && (len(err.Error()) > 200 || strings.ContainsAny(err.Error(), "\x00\x03\x07")) {
				t.Errorf("%s in %s: the error holds bytes of the source: %q", c.name, stage, err)
			}
		}
	}
	p := validPipeline()
	p.VertexSource = spirvSource(MaxSPIRVBytes + 4)
	if err, want := p.Validate(), "gpu3d: PipelineDesc.VertexSource has 1048580 bytes, the limit is 1048576"; err == nil || err.Error() != want {
		t.Errorf("error %v, want %q", err, want)
	}
}

// TestIsSPIRV tests that only a source that starts with the four bytes of the magic number is a module.
func TestIsSPIRV(t *testing.T) {
	for _, c := range []struct {
		source string
		want   bool
	}{
		{"\x03\x02\x23\x07", true},
		{spirvSource(64), true},
		{"", false},
		{"\x03\x02\x23", false},
		{"\x07\x23\x02\x03", false},
		{" \x03\x02\x23\x07", false},
		{"#include <metal_stdlib>", false},
		{"struct VSIn {", false},
	} {
		if got := IsSPIRV(c.source); got != c.want {
			t.Errorf("IsSPIRV(%q) = %t, want %t", c.source, got, c.want)
		}
	}
}

// TestPipelineDescZeroTopologyAndStrides tests that a descriptor that sets no topology and no static stride
// draws triangles with the stride of each draw, as each descriptor did before the fields. With the mode,
// each vertex buffer has a static stride.
func TestPipelineDescZeroTopologyAndStrides(t *testing.T) {
	p := validPipeline()
	if p.Topology != TopologyTriangles || p.StaticStrideMode || p.StaticStrides != [16]int{} {
		t.Errorf("topology %d, static stride mode %t, and static strides %v, want triangles and no static stride", p.Topology, p.StaticStrideMode, p.StaticStrides)
	}
	if len(p.StaticStrides) != maxVertexBuffers {
		t.Errorf("%d static strides, want one for each of the %d vertex buffers", len(p.StaticStrides), maxVertexBuffers)
	}
	for i := range p.StaticStrides {
		p.StaticStrides[i] = 4 * (i + 1)
	}
	expectError(t, p.Validate(), "PipelineDesc.StaticStrides[0] is 4 without PipelineDesc.StaticStrideMode")
	p.StaticStrideMode = true
	expectError(t, p.Validate(), "")
}

// TestPipelineDescSameSlot tests that two attributes cannot share a slot.
func TestPipelineDescSameSlot(t *testing.T) {
	p := validPipeline()
	p.Attributes = []Attribute{
		{Slot: 3, Buffer: 0, Offset: 0, Format: FormatRGB32F},
		{Slot: 3, Buffer: 1, Offset: 0, Format: FormatRGB32F},
	}
	expectError(t, p.Validate(), "Attribute.Slot")
	p.Attributes[1].Slot = 4
	expectError(t, p.Validate(), "")
}

// TestPipelineDescTargetFormat tests that a pipeline accepts an open target and each color format, and
// that it refuses a depth format and a vertex format. HasDepth changes nothing.
func TestPipelineDescTargetFormat(t *testing.T) {
	for f := FormatUnknown; f <= FormatRG16Uint; f++ {
		p := validPipeline()
		p.TargetFormat = f
		for _, depth := range []bool{false, true} {
			p.HasDepth = depth
			field := ""
			if f != FormatUnknown && !f.Color() {
				field = "PipelineDesc.TargetFormat"
			}
			if err := p.Validate(); (err != nil) != (field != "") {
				t.Errorf("format %d, depth %t: error %v, want an error: %t", f, depth, err, field != "")
			} else if err != nil {
				expectError(t, err, field)
			}
		}
	}
}

// TestShaderLanguageZero tests that the zero value is HLSL, so a device that does not set a language
// keeps HLSL.
func TestShaderLanguageZero(t *testing.T) {
	var l ShaderLanguage
	if l != ShaderHLSL || ShaderMSL == ShaderHLSL {
		t.Errorf("zero value %d, ShaderHLSL %d, ShaderMSL %d, want the zero value to be HLSL only", l, ShaderHLSL, ShaderMSL)
	}
	if ShaderSPIRV == ShaderHLSL || ShaderSPIRV == ShaderMSL {
		t.Errorf("ShaderSPIRV %d equals ShaderHLSL %d or ShaderMSL %d", ShaderSPIRV, ShaderHLSL, ShaderMSL)
	}
}

// TestPipelineDescBufferDivisor tests that the attributes of one vertex buffer share one divisor. The
// input assembler steps each buffer once for each vertex or once for each d instances.
func TestPipelineDescBufferDivisor(t *testing.T) {
	p := validPipeline()
	p.Attributes = []Attribute{
		{Slot: 0, Buffer: 0, Offset: 0, Format: FormatRG32F},
		{Slot: 1, Buffer: 0, Offset: 8, Format: FormatRG32F, Divisor: 1},
	}
	expectError(t, p.Validate(), "Attribute.Divisor")
	p.Attributes[0].Divisor = 2
	expectError(t, p.Validate(), "Attribute.Divisor")
	p.Attributes[0].Divisor = 1
	expectError(t, p.Validate(), "")
	p.Attributes[0].Divisor = 0
	p.Attributes[1].Buffer = 1
	expectError(t, p.Validate(), "")
}

func TestViewportValidate(t *testing.T) {
	runEditCases(t, Viewport{W: 64, H: 64, MinZ: 0, MaxZ: 1}, []editCase[Viewport]{
		{name: "base"},
		{name: "x smallest", edit: func(v *Viewport) { v.X = -32768 }},
		{name: "x largest", edit: func(v *Viewport) { v.X = 32767; v.W = 0 }},
		{name: "x above largest", edit: func(v *Viewport) { v.X = 32768 }, field: "Viewport.X"},
		{name: "x below smallest", edit: func(v *Viewport) { v.X = -32769 }, field: "Viewport.X"},
		{name: "x plus w at largest", edit: func(v *Viewport) { v.X = 0; v.W = 32767 }},
		{name: "x plus w above largest", edit: func(v *Viewport) { v.X = 32767; v.W = 1 }, field: "Viewport.X"},
		{name: "x smallest plus w largest", edit: func(v *Viewport) { v.X = -32768; v.W = 32768 }},
		{name: "y smallest", edit: func(v *Viewport) { v.Y = -32768 }},
		{name: "y largest", edit: func(v *Viewport) { v.Y = 32767; v.H = 0 }},
		{name: "y above largest", edit: func(v *Viewport) { v.Y = 32768 }, field: "Viewport.Y"},
		{name: "y below smallest", edit: func(v *Viewport) { v.Y = -32769 }, field: "Viewport.Y"},
		{name: "y plus h at largest", edit: func(v *Viewport) { v.Y = 0; v.H = 32767 }},
		{name: "y plus h above largest", edit: func(v *Viewport) { v.Y = 32767; v.H = 1 }, field: "Viewport.Y"},
		{name: "y smallest plus h largest", edit: func(v *Viewport) { v.Y = -32768; v.H = 32768 }},
		{name: "w smallest", edit: func(v *Viewport) { v.W = 0 }},
		{name: "w largest", edit: func(v *Viewport) { v.W = 32768; v.X = -32768 }},
		{name: "w above largest", edit: func(v *Viewport) { v.W = 32769 }, field: "Viewport.W"},
		{name: "w negative", edit: func(v *Viewport) { v.W = -1 }, field: "Viewport.W"},
		{name: "h smallest", edit: func(v *Viewport) { v.H = 0 }},
		{name: "h largest", edit: func(v *Viewport) { v.H = 32768; v.Y = -32768 }},
		{name: "h above largest", edit: func(v *Viewport) { v.H = 32769 }, field: "Viewport.H"},
		{name: "h negative", edit: func(v *Viewport) { v.H = -1 }, field: "Viewport.H"},
		{name: "minz smallest", edit: func(v *Viewport) { v.MinZ = 0 }},
		{name: "minz and maxz largest", edit: func(v *Viewport) { v.MinZ = 1; v.MaxZ = 1 }},
		{name: "minz negative", edit: func(v *Viewport) { v.MinZ = -0.5 }, field: "Viewport.MinZ"},
		{name: "minz above largest", edit: func(v *Viewport) { v.MinZ = 1.5; v.MaxZ = 1.5 }, field: "Viewport.MinZ"},
		{name: "minz above maxz", edit: func(v *Viewport) { v.MinZ = 0.5; v.MaxZ = 0.25 }, field: "Viewport.MinZ"},
		{name: "maxz smallest", edit: func(v *Viewport) { v.MaxZ = 0 }},
		{name: "maxz largest", edit: func(v *Viewport) { v.MaxZ = 1 }},
		{name: "maxz negative", edit: func(v *Viewport) { v.MaxZ = -0.5 }, field: "Viewport.MaxZ"},
		{name: "maxz above largest", edit: func(v *Viewport) { v.MaxZ = 1.5 }, field: "Viewport.MaxZ"},
	})
}

// TestViewportNonFinite tests that NaN and infinities fail in each field.
func TestViewportNonFinite(t *testing.T) {
	values := []struct {
		name  string
		value float32
	}{
		{"NaN", float32(math.NaN())},
		{"+Inf", float32(math.Inf(1))},
		{"-Inf", float32(math.Inf(-1))},
	}
	fields := []struct {
		field string
		set   func(*Viewport, float32)
	}{
		{"Viewport.X", func(v *Viewport, f float32) { v.X = f }},
		{"Viewport.Y", func(v *Viewport, f float32) { v.Y = f }},
		{"Viewport.W", func(v *Viewport, f float32) { v.W = f }},
		{"Viewport.H", func(v *Viewport, f float32) { v.H = f }},
		{"Viewport.MinZ", func(v *Viewport, f float32) { v.MinZ = f }},
		{"Viewport.MaxZ", func(v *Viewport, f float32) { v.MaxZ = f }},
	}
	for _, f := range fields {
		for _, val := range values {
			t.Run(f.field+" "+val.name, func(t *testing.T) {
				v := Viewport{W: 64, H: 64, MinZ: 0, MaxZ: 1}
				f.set(&v, val.value)
				expectError(t, v.Validate(), f.field)
			})
		}
	}
}

func TestVertexBufferValidate(t *testing.T) {
	runEditCases(t, VertexBuffer{Buffer: fakeBuffer{}, Stride: 16, Offset: 0}, []editCase[VertexBuffer]{
		{name: "base"},
		{name: "buffer nil", edit: func(v *VertexBuffer) { v.Buffer = nil }, field: "VertexBuffer.Buffer"},
		{name: "stride smallest", edit: func(v *VertexBuffer) { v.Stride = 0 }},
		{name: "stride largest", edit: func(v *VertexBuffer) { v.Stride = 2048 }},
		{name: "stride above largest", edit: func(v *VertexBuffer) { v.Stride = 2052 }, field: "VertexBuffer.Stride"},
		{name: "stride not aligned", edit: func(v *VertexBuffer) { v.Stride = 9 }, field: "VertexBuffer.Stride"},
		{name: "stride negative", edit: func(v *VertexBuffer) { v.Stride = -1 }, field: "VertexBuffer.Stride"},
		{name: "offset smallest", edit: func(v *VertexBuffer) { v.Offset = 0 }},
		{name: "offset largest", edit: func(v *VertexBuffer) { v.Offset = 268435456 }},
		{name: "offset above largest", edit: func(v *VertexBuffer) { v.Offset = 268435460 }, field: "VertexBuffer.Offset"},
		{name: "offset not aligned", edit: func(v *VertexBuffer) { v.Offset = 3 }, field: "VertexBuffer.Offset"},
		{name: "offset negative", edit: func(v *VertexBuffer) { v.Offset = -1 }, field: "VertexBuffer.Offset"},
	})
}

func TestDrawCallValidate(t *testing.T) {
	runEditCases(t, validDrawCall(), []editCase[DrawCall]{
		{name: "base"},
		{name: "target nil", edit: func(c *DrawCall) { c.Target = nil }, field: "DrawCall.Target"},
		{name: "pipeline nil", edit: func(c *DrawCall) { c.Pipeline = nil }, field: "DrawCall.Pipeline"},
		{name: "no vertex buffers", edit: func(c *DrawCall) { c.VertexBuffers = nil }},
		{name: "sixteen vertex buffers", edit: func(c *DrawCall) { c.VertexBuffers = manyVertexBuffers(16) }},
		{name: "seventeen vertex buffers", edit: func(c *DrawCall) { c.VertexBuffers = manyVertexBuffers(17) }, field: "DrawCall.VertexBuffers"},
		{name: "vertex buffer nil", edit: func(c *DrawCall) { c.VertexBuffers = []VertexBuffer{{Stride: 16}} }, field: "VertexBuffer.Buffer"},
		{name: "vertex buffer stride above largest", edit: func(c *DrawCall) {
			c.VertexBuffers = []VertexBuffer{{Buffer: fakeBuffer{}, Stride: 2052}}
		}, field: "VertexBuffer.Stride"},
		{name: "index size 2", edit: withIndex(2, 0)},
		{name: "index size 4", edit: withIndex(4, 0)},
		{name: "index size 3", edit: withIndex(3, 0), field: "DrawCall.IndexSize"},
		{name: "index size 0 with index buffer", edit: withIndex(0, 0), field: "DrawCall.IndexSize"},
		{name: "index offset smallest", edit: withIndex(4, 0)},
		{name: "index offset multiple of size", edit: withIndex(4, 4)},
		{name: "index offset not a multiple of size", edit: withIndex(4, 2), field: "DrawCall.IndexOffset"},
		{name: "index offset negative", edit: withIndex(4, -4), field: "DrawCall.IndexOffset"},
		{name: "index offset negative without index buffer", edit: func(c *DrawCall) { c.IndexOffset = -4 }, field: "DrawCall.IndexOffset"},
		{name: "index offset 256 MiB", edit: withIndex(4, 256<<20)},
		{name: "index offset 256 MiB plus four", edit: withIndex(4, (256<<20)+4), field: "DrawCall.IndexOffset"},
		{name: "index offset 256 MiB plus four without index buffer", edit: func(c *DrawCall) { c.IndexOffset = (256 << 20) + 4 }, field: "DrawCall.IndexOffset"},
		{name: "vs constants 16 bytes", edit: func(c *DrawCall) { c.VSConstants = make([]byte, 16) }},
		{name: "vs constants largest", edit: func(c *DrawCall) { c.VSConstants = make([]byte, 65536) }},
		{name: "vs constants above largest", edit: func(c *DrawCall) { c.VSConstants = make([]byte, 65552) }, field: "DrawCall.VSConstants"},
		{name: "vs constants not a multiple of 16", edit: func(c *DrawCall) { c.VSConstants = make([]byte, 15) }, field: "DrawCall.VSConstants"},
		{name: "fs constants largest", edit: func(c *DrawCall) { c.FSConstants = make([]byte, 65536) }},
		{name: "fs constants above largest", edit: func(c *DrawCall) { c.FSConstants = make([]byte, 65552) }, field: "DrawCall.FSConstants"},
		{name: "fs constants not a multiple of 16", edit: func(c *DrawCall) { c.FSConstants = make([]byte, 17) }, field: "DrawCall.FSConstants"},
		{name: "viewport width above largest", edit: func(c *DrawCall) { c.Viewport.W = 32769 }, field: "Viewport.W"},
		{name: "scissor largest", edit: func(c *DrawCall) { c.Scissor = image.Rect(0, 0, 8192, 8192) }},
		{name: "scissor empty", edit: func(c *DrawCall) { c.Scissor = image.Rect(3, 3, 3, 3) }},
		{name: "scissor min negative", edit: func(c *DrawCall) { c.Scissor = image.Rect(-1, 0, 8, 8) }, field: "DrawCall.Scissor"},
		// image.Rect swaps inverted corners, so the literal keeps Min above Max.
		{name: "scissor min above max", edit: func(c *DrawCall) {
			c.Scissor = image.Rectangle{Min: image.Pt(5, 0), Max: image.Pt(4, 8)}
		}, field: "DrawCall.Scissor"},
		{name: "scissor max above largest", edit: func(c *DrawCall) { c.Scissor = image.Rect(0, 0, 8193, 8) }, field: "DrawCall.Scissor"},
		{name: "first largest with count zero", edit: func(c *DrawCall) { c.First = 2147483647; c.Count = 0 }},
		{name: "first plus count at largest", edit: func(c *DrawCall) { c.First = 2147483646; c.Count = 1 }},
		{name: "first negative", edit: func(c *DrawCall) { c.First = -1 }, field: "DrawCall.First"},
		{name: "first plus count above largest", edit: func(c *DrawCall) { c.First = 2147483647; c.Count = 1 }, field: "DrawCall.First"},
		{name: "first max int with count one", edit: func(c *DrawCall) { c.First = math.MaxInt; c.Count = 1 }, field: "DrawCall.First"},
		{name: "count smallest", edit: func(c *DrawCall) { c.Count = 0 }},
		{name: "count largest", edit: func(c *DrawCall) { c.Count = 16777216 }},
		{name: "count above largest", edit: func(c *DrawCall) { c.Count = 16777217 }, field: "DrawCall.Count"},
		{name: "count negative", edit: func(c *DrawCall) { c.Count = -1 }, field: "DrawCall.Count"},
		{name: "base vertex smallest", edit: func(c *DrawCall) { c.BaseVertex = -16777216 }},
		{name: "base vertex largest", edit: func(c *DrawCall) { c.BaseVertex = 16777216 }},
		{name: "base vertex below smallest", edit: func(c *DrawCall) { c.BaseVertex = -16777217 }, field: "DrawCall.BaseVertex"},
		{name: "base vertex above largest", edit: func(c *DrawCall) { c.BaseVertex = 16777217 }, field: "DrawCall.BaseVertex"},
		{name: "instances zero", edit: func(c *DrawCall) { c.Instances = 0 }},
		{name: "instances one", edit: func(c *DrawCall) { c.Instances = 1 }},
		{name: "instances largest", edit: func(c *DrawCall) { c.Instances = 65536 }},
		{name: "instances above largest", edit: func(c *DrawCall) { c.Instances = 65537 }, field: "DrawCall.Instances"},
		{name: "instances negative", edit: func(c *DrawCall) { c.Instances = -1 }, field: "DrawCall.Instances"},
		{name: "topology lines", edit: func(c *DrawCall) { c.Topology = TopologyLines }},
		{name: "topology points", edit: func(c *DrawCall) { c.Topology = TopologyPoints }},
		{name: "topology above largest", edit: func(c *DrawCall) { c.Topology = TopologyPoints + 1 }, field: "DrawCall.Topology"},
		{name: "topology negative", edit: func(c *DrawCall) { c.Topology = -1 }, field: "DrawCall.Topology"},
		{name: "count times instances largest", edit: func(c *DrawCall) { c.Count = 256; c.Instances = 65536 }},
		{name: "count times instances above largest", edit: func(c *DrawCall) { c.Count = 257; c.Instances = 65536 }, field: "DrawCall.Instances"},
		{name: "largest count with two instances", edit: func(c *DrawCall) { c.Count = 16777216; c.Instances = 2 }, field: "DrawCall.Instances"},
		// With an int of 32 bits, the first product is 0 and the second one is negative.
		{name: "largest count with the most instances", edit: func(c *DrawCall) { c.Count = 1 << 24; c.Instances = 1 << 16 }, field: "DrawCall.Instances"},
		{name: "largest count with 128 instances", edit: func(c *DrawCall) { c.Count = 1 << 24; c.Instances = 128 }, field: "DrawCall.Instances"},
	})
}

// depthTexture is a depth target that differs from the fakeTexture color target of validDrawCall.
type depthTexture struct{ fakeTexture }

func TestDrawCallDepthStencil(t *testing.T) {
	runEditCases(t, validDrawCall(), []editCase[DrawCall]{
		{name: "depth target with the tests off", edit: func(c *DrawCall) { c.DepthTarget = depthTexture{} }},
		{name: "depth target with both tests", edit: func(c *DrawCall) {
			c.DepthTarget = depthTexture{}
			c.DepthStencil = validDepthStencil()
		}},
		{name: "depth test without a depth target", edit: func(c *DrawCall) {
			c.DepthStencil = DepthStencil{DepthTest: true, DepthFunc: CompareLess}
		}, field: "DrawCall.DepthTarget"},
		{name: "stencil test without a depth target", edit: func(c *DrawCall) {
			c.DepthStencil = DepthStencil{StencilTest: true}
		}, field: "DrawCall.DepthTarget"},
		{name: "depth write without a depth target", edit: func(c *DrawCall) {
			c.DepthStencil = DepthStencil{DepthWrite: true}
		}, field: "DrawCall.DepthTarget"},
		{name: "bad state", edit: func(c *DrawCall) {
			c.DepthTarget = depthTexture{}
			c.DepthStencil = validDepthStencil()
			c.DepthStencil.Back.PassOp = 9
		}, field: "DepthStencil.Back.PassOp"},
		{name: "depth target is the color target", edit: func(c *DrawCall) {
			c.DepthTarget = c.Target
		}, field: "DrawCall.DepthTarget"},
	})
}

// namedTexture is a color texture. Two namedTexture values with different names are different textures.
type namedTexture struct {
	fakeTexture
	name string
}

// validCopy returns a copy that passes Validate: a box of 24 x 20 texels.
func validCopy() TextureCopy {
	return TextureCopy{
		Src:       namedTexture{name: "src"},
		Dst:       namedTexture{name: "dst"},
		SrcRect:   image.Rect(12, 16, 36, 36),
		DstOrigin: image.Pt(8, 4),
	}
}

func TestTextureCopyValidate(t *testing.T) {
	runEditCases(t, validCopy(), []editCase[TextureCopy]{
		{name: "valid"},
		{name: "flip", edit: func(c *TextureCopy) { c.FlipY = true }},
		{name: "largest", edit: func(c *TextureCopy) {
			c.SrcRect, c.DstOrigin = image.Rect(0, 0, 8192, 8192), image.Point{}
		}},
		{name: "one texel at the last corner", edit: func(c *TextureCopy) {
			c.SrcRect, c.DstOrigin = image.Rect(8191, 8191, 8192, 8192), image.Pt(8191, 8191)
		}},
		{name: "nil source", edit: func(c *TextureCopy) { c.Src = nil }, field: "TextureCopy.Src"},
		{name: "nil destination", edit: func(c *TextureCopy) { c.Dst = nil }, field: "TextureCopy.Dst"},
		{name: "one texture", edit: func(c *TextureCopy) { c.Dst = c.Src }, field: "TextureCopy.Dst"},
		{name: "empty width", edit: func(c *TextureCopy) { c.SrcRect = image.Rect(4, 4, 4, 9) }, field: "TextureCopy.SrcRect"},
		{name: "empty height", edit: func(c *TextureCopy) { c.SrcRect = image.Rect(4, 4, 9, 4) }, field: "TextureCopy.SrcRect"},
		{name: "min above max", edit: func(c *TextureCopy) {
			c.SrcRect = image.Rectangle{Min: image.Pt(9, 9), Max: image.Pt(4, 20)}
		}, field: "TextureCopy.SrcRect"},
		{name: "negative source", edit: func(c *TextureCopy) { c.SrcRect = image.Rect(-1, 0, 4, 4) }, field: "TextureCopy.SrcRect"},
		{name: "source above the limit", edit: func(c *TextureCopy) { c.SrcRect = image.Rect(0, 0, 8193, 4) }, field: "TextureCopy.SrcRect"},
		{name: "negative destination", edit: func(c *TextureCopy) { c.DstOrigin = image.Pt(0, -1) }, field: "TextureCopy.DstOrigin"},
		{name: "destination above the limit", edit: func(c *TextureCopy) { c.DstOrigin = image.Pt(8169, 0) }, field: "TextureCopy.DstOrigin"},
	})
}

// TestTextureCopyDstRect returns the destination rectangle: the size of SrcRect at DstOrigin.
func TestTextureCopyDstRect(t *testing.T) {
	c := validCopy()
	if got, want := c.DstRect(), image.Rect(8, 4, 32, 24); got != want {
		t.Fatalf("DstRect = %v, want %v", got, want)
	}
	c.FlipY = true
	if got, want := c.DstRect(), image.Rect(8, 4, 32, 24); got != want {
		t.Fatalf("DstRect with FlipY = %v, want %v", got, want)
	}
}

// TestValidateCopyFormats accepts each pair of one format, and each pair of the four 8-bit RGBA formats
// that does not write alpha from an X byte. It refuses every other pair with the reason.
func TestValidateCopyFormats(t *testing.T) {
	accepted := [][2]Format{
		{FormatRGBA8, FormatRGBA8}, {FormatBGRA8, FormatBGRA8}, {FormatRGBX8, FormatRGBX8}, {FormatBGRX8, FormatBGRX8},
		{FormatR8, FormatR8}, {FormatRGBA16F, FormatRGBA16F},
		{FormatBGRA8, FormatRGBA8}, {FormatRGBA8, FormatBGRA8},
		{FormatRGBA8, FormatRGBX8}, {FormatBGRA8, FormatRGBX8}, {FormatRGBA8, FormatBGRX8}, {FormatBGRA8, FormatBGRX8},
		{FormatRGBX8, FormatBGRX8}, {FormatBGRX8, FormatRGBX8},
	}
	for _, p := range accepted {
		if err := ValidateCopyFormats(p[0], p[1]); err != nil {
			t.Errorf("ValidateCopyFormats(%d, %d) = %v, want nil", p[0], p[1], err)
		}
	}
	refused := []struct {
		src, dst Format
		text     string
	}{
		{FormatRGBX8, FormatRGBA8, "gpu3d: a copy from format 3 to format 1 writes alpha from an unused byte"},
		{FormatBGRX8, FormatRGBA8, "gpu3d: a copy from format 4 to format 1 writes alpha from an unused byte"},
		{FormatRGBX8, FormatBGRA8, "gpu3d: a copy from format 3 to format 2 writes alpha from an unused byte"},
		{FormatR8, FormatRGBA8, "gpu3d: a copy from format 10 to format 1 is not supported"},
		{FormatRGBA16F, FormatRGBA8, "gpu3d: a copy from format 11 to format 1 is not supported"},
		{FormatRGBA8, FormatR8, "gpu3d: a copy from format 1 to format 10 is not supported"},
		{FormatD24S8, FormatD24S8, "gpu3d: copy source format 12 is not a color format"},
		{FormatRGBA8, FormatD24S8, "gpu3d: copy destination format 12 is not a color format"},
		{FormatUnknown, FormatRGBA8, "gpu3d: copy source format 0 is not a color format"},
		{FormatRGBA8, FormatR32F, "gpu3d: copy destination format 5 is not a color format"},
	}
	for _, c := range refused {
		err := ValidateCopyFormats(c.src, c.dst)
		if err == nil || err.Error() != c.text {
			t.Errorf("ValidateCopyFormats(%d, %d) = %v, want %q", c.src, c.dst, err, c.text)
		}
	}
}
