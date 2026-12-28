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

// Package gpu3d holds plain 3D descriptors and the Device interface.
package gpu3d

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
)

// Limits of the descriptors. Each value is an inclusive bound.
const (
	maxBufferBytes     = 256 << 20 // largest buffer, in bytes
	maxTextureSide     = 8192      // largest texture width and height
	maxTextureBytes    = 256 << 20 // largest texture, Width*Height*Format.Size()
	MaxShaderBytes     = 256 << 10 // largest shader source of a text language, in bytes, so a device compiles no longer text
	MaxSPIRVBytes      = 1 << 20   // largest SPIR-V module, in bytes; the module of a text has about four times its bytes
	maxEntryBytes      = 64        // longest entry point name, in bytes
	maxAttributes      = 16        // attributes of one pipeline
	maxAttributeSlot   = 15        // shader input slot
	maxAttributeBuffer = 15        // vertex buffer index
	maxAttributeOffset = 2047      // byte offset in a vertex
	maxBlendMask       = 15        // four color bits
	maxBlendOp         = 4         // largest blend operation
	maxCullFace        = 2         // 0 none, 1 front, 2 back
	maxVertexBuffers   = 16        // vertex buffers of one draw
	maxVertexStride    = 2048      // bytes between two vertices
	maxVertexOffset    = 256 << 20 // byte offset of a vertex buffer
	vertexAlign        = 4         // alignment of each vertex element in its buffer, in bytes
	maxConstBytes      = 65536     // shader constants, in bytes
	maxScissorSide     = 8192      // largest scissor corner coordinate
	minViewportOrigin  = -32768    // smallest viewport X and Y
	maxViewportOrigin  = 32767     // largest viewport X and Y
	maxViewportSide    = 32768     // largest viewport W and H
	maxDrawCount       = 1 << 24   // vertices or indexes of one draw
	maxBaseVertex      = 1 << 24   // magnitude of the base vertex
	maxInstances       = 1 << 16   // instances of one draw
	maxDivisor         = 1 << 16   // instances that read one value of an attribute
	maxFirstPlusCount  = 1<<31 - 1 // largest First, and largest First plus Count
	maxIndexOffset     = 256 << 20 // byte offset of the first index
	maxViewportEnd     = 32767     // largest X plus W, and largest Y plus H
	maxTextureSlots    = 16        // texture bindings of one stage
	minLODBias         = -16       // smallest sampler LOD bias
	maxLODBias         = 15.99     // largest sampler LOD bias
)

// ErrCompilerUnavailable marks a failure of the shader compiler, not of the shader text. A compiler
// process that did not start is an example. A device does not record a failed compile whose error wraps
// it, so the next pipeline with the same text compiles again.
var ErrCompilerUnavailable = errors.New("gpu3d: the shader compiler is not available")

// Format is the layout of one texel or one vertex element.
type Format uint8

const (
	// FormatUnknown is the zero value. No resource accepts it.
	FormatUnknown Format = iota
	// FormatRGBA8 is four unsigned bytes in R, G, B, A order.
	FormatRGBA8
	// FormatBGRA8 is four unsigned bytes in B, G, R, A order.
	FormatBGRA8
	// FormatRGBX8 is FormatRGBA8 with an unused alpha byte.
	FormatRGBX8
	// FormatBGRX8 is FormatBGRA8 with an unused alpha byte.
	FormatBGRX8
	// FormatR32F is one 32-bit float.
	FormatR32F
	// FormatRG32F is two 32-bit floats.
	FormatRG32F
	// FormatRGB32F is three 32-bit floats.
	FormatRGB32F
	// FormatRGBA32F is four 32-bit floats.
	FormatRGBA32F
	// FormatRGBA8Vertex is 4 normalized bytes as a vertex attribute.
	FormatRGBA8Vertex
	// FormatR8 is one unsigned byte. A shader reads it as (R, 0, 0, 1).
	FormatR8
	// FormatRGBA16F is four 16-bit floats in R, G, B, A order.
	FormatRGBA16F
	// FormatD24S8 is a 24-bit normalized depth and an 8-bit stencil in one 32-bit texel. A shader that
	// samples it reads the depth as (D, 0, 0, 1).
	FormatD24S8
	// FormatRG16Uint is two unsigned 16-bit integers as a vertex attribute. A shader reads them as the
	// unsigned integers (R, G, 0, 1).
	FormatRG16Uint
)

// Size returns the number of bytes of one element of f, or 0 for an unknown format.
func (f Format) Size() int {
	switch f {
	case FormatR8:
		return 1
	case FormatRGBA8, FormatBGRA8, FormatRGBX8, FormatBGRX8, FormatR32F, FormatRGBA8Vertex, FormatD24S8, FormatRG16Uint:
		return 4
	case FormatRG32F, FormatRGBA16F:
		return 8
	case FormatRGB32F:
		return 12
	case FormatRGBA32F:
		return 16
	}
	return 0
}

// The memory of a GPU that a texture takes. A GPU stores a texture in tiles, so a texture of 1 by 8192 texels
// takes much more memory than its texels. Both values are estimates. The driver of an NVIDIA GTX 1660 Ti took
// 512 KiB for 1 by 8192 texels of FormatR8, and 64 KiB for a render target of one texel.
const (
	tileSide = 128 // side of a tile, in texels

	// MinResourceBytes is the smallest number of bytes that counts for one texture or one closed buffer.
	MinResourceBytes = 64 << 10
)

// TiledBytes returns the bytes of w by h texels of the format f, with both sides rounded up to whole tiles.
func TiledBytes(w, h int, f Format) int {
	up := func(side int) int { return (side + tileSide - 1) / tileSide * tileSide }
	return up(w) * up(h) * f.Size()
}

// MemoryBytes returns an estimate of the GPU memory of a texture: its whole tiles, and at least
// MinResourceBytes. A limit on GPU memory counts it.
func (d TextureDesc) MemoryBytes() int {
	return max(TiledBytes(d.Width, d.Height, d.Format), MinResourceBytes)
}

// Color reports whether f is a color format that a texture can use. A shader that samples
// FormatRGBX8 or FormatBGRX8 reads the stored alpha byte, so the caller replaces that alpha.
func (f Format) Color() bool {
	switch f {
	case FormatRGBA8, FormatBGRA8, FormatRGBX8, FormatBGRX8, FormatR8, FormatRGBA16F:
		return true
	}
	return false
}

// Depth reports whether f is a depth and stencil format.
func (f Format) Depth() bool {
	return f == FormatD24S8
}

// Vertex reports whether f is a format that a vertex attribute can use.
func (f Format) Vertex() bool {
	switch f {
	case FormatR32F, FormatRG32F, FormatRGB32F, FormatRGBA32F, FormatRGBA8Vertex, FormatRG16Uint:
		return true
	}
	return false
}

// Usage is a set of bits that tells how a resource is bound.
type Usage uint8

const (
	// UsageVertex binds a buffer as vertex data.
	UsageVertex Usage = 1 << iota
	// UsageIndex binds a buffer as index data.
	UsageIndex
	// UsageConstant binds a buffer as shader constants.
	UsageConstant
	// UsageRenderTarget lets a draw or a clear write a texture.
	UsageRenderTarget
	// UsageSampled lets a shader read a texture.
	UsageSampled
	// UsageDepthStencil lets a draw test and write the depth and the stencil of a texture.
	UsageDepthStencil
)

// BufferDesc describes a buffer.
type BufferDesc struct {
	Size  int   // size in bytes
	Usage Usage // binding bits
}

// TextureDesc describes a 2D texture with one mip level.
type TextureDesc struct {
	Width, Height int    // size in texels
	Format        Format // a color format or a depth format
	Usage         Usage  // render target and sampled bits of a color format; depth and sampled bits of a depth format
}

// Wrap is the address mode of one texture coordinate.
type Wrap uint8

const (
	// WrapRepeat repeats the texture.
	WrapRepeat Wrap = iota
	// WrapClampToEdge reads the edge texel outside the texture.
	WrapClampToEdge
	// WrapClampToBorder reads the border color outside the texture.
	WrapClampToBorder
	// WrapMirrorRepeat repeats the texture and mirrors every second copy.
	WrapMirrorRepeat
)

// Filter selects the nearest texel or a linear blend of texels.
type Filter uint8

const (
	// FilterNearest reads the nearest texel or level.
	FilterNearest Filter = iota
	// FilterLinear blends the nearest texels or levels.
	FilterLinear
)

// SamplerDesc describes a sampler state. A texture has one level, so MipFilter selects only how the
// device reads that level.
type SamplerDesc struct {
	WrapS, WrapT, WrapR             Wrap       // address modes of the three coordinates
	MinFilter, MagFilter, MipFilter Filter     // filters of minification, magnification, and levels
	LODBias                         float32    // added to the level of detail, -16 to 15.99
	MinLOD, MaxLOD                  float32    // range of the level of detail, finite, MinLOD at most MaxLOD
	Border                          [4]float32 // finite color of WrapClampToBorder
}

// TextureBinding binds a texture and a sampler state to one slot of a shader stage.
// A nil Texture leaves the slot empty.
type TextureBinding struct {
	Texture Texture     // a texture with UsageSampled, not the target of the draw
	Sampler SamplerDesc // the sampler state of the slot
}

// Attribute maps one vertex element to a shader input slot.
type Attribute struct {
	Slot   int    // shader input slot, 0 to 15
	Buffer int    // vertex buffer index, 0 to 15
	Offset int    // byte offset in the vertex, 0 to 2047 and a multiple of 4
	Format Format // a vertex format
	// Divisor is 0 for data of each vertex. A divisor d from 1 to 65536 reads one value for each d
	// instances. The attributes of one buffer have one divisor.
	Divisor int
}

// Blend is the blend state of a pipeline. The factors and operations are virgl numbers.
type Blend struct {
	Enable                                 bool  // blending is on
	SrcRGB, DstRGB, OpRGB, SrcA, DstA, OpA uint8 // the virgl numbers
	WriteMask                              uint8 // bit 0 R to bit 3 A
}

// ShaderLanguage is the language of the shader source that a device compiles.
type ShaderLanguage uint8

const (
	// ShaderHLSL is HLSL for shader model 5.0. It is the zero value.
	ShaderHLSL ShaderLanguage = iota
	// ShaderMSL is the Metal Shading Language 2.1.
	ShaderMSL
	// ShaderSPIRV is a SPIR-V 1.6 module for Vulkan 1.3. The source is the bytes of the module: its words of
	// 32 bits in little-endian order, which start with the magic number spirvMagic.
	ShaderSPIRV
)

// spirvMagic is the first word of each SPIR-V module.
const spirvMagic = 0x07230203

// IsSPIRV reports whether source starts with the magic number of a SPIR-V module in little-endian order. No
// text of HLSL or MSL starts with these four bytes, because the byte 0x03 is not a character of a text.
func IsSPIRV(source string) bool {
	return len(source) >= 4 && binary.LittleEndian.Uint32([]byte(source[:4])) == spirvMagic
}

// PipelineDesc describes a shader pair and its fixed state.
type PipelineDesc struct {
	// VertexSource and FragmentSource hold the shader source in the language of the device. A source is not
	// empty. A text has at most MaxShaderBytes, and a SPIR-V module has at most MaxSPIRVBytes.
	VertexSource, FragmentSource string
	VertexEntry, FragmentEntry   string      // entry point names, 1 to 64 bytes of [A-Za-z0-9_], no leading digit
	Attributes                   []Attribute // at most 16 attributes with distinct slots
	Blend                        Blend       // blend state
	CullFace                     uint8       // 0 none, 1 front, 2 back
	FrontCCW                     bool        // front faces are counterclockwise
	Scissor                      bool        // scissor in rows of the target
	// TargetFormat is the format of the render target that the pipeline draws into. It is the format of the
	// descriptor of the texture, not a format of the device, so FormatRGBX8 differs from FormatRGBA8. The
	// decoder always sets it. FormatUnknown leaves the target open: a device that binds the format at
	// NewPipeline defaults it to FormatRGBA8, and a device that reads the target at the draw accepts it.
	TargetFormat Format
	// HasDepth tells that each draw of the pipeline has a depth target. A device that reads the depth
	// target at the draw ignores it.
	HasDepth bool
	// Topology is the topology of each draw of the pipeline. A device that builds the topology into the
	// pipeline reads it, and its caller sets it to DrawCall.Topology. A device that reads the topology at the
	// draw ignores it. The zero value is TopologyTriangles.
	Topology Topology
	// StaticStrideMode tells that the pipeline fixes the stride of each vertex buffer that an attribute
	// reads. Without it, each draw gives each stride in VertexBuffer.Stride, and StaticStrides is all 0.
	// With it, StaticStrides holds the strides, and each draw of the pipeline gives the same values in
	// VertexBuffer.Stride.
	//
	// A device that cannot set each stride at the draw reads the two fields. Vulkan sets the strides of
	// all vertex buffers at the draw or none of them, and it refuses a stride of a draw that is above 0 and
	// below the end of an attribute of the buffer. So the caller of such a device sets the mode for a draw
	// with such a stride, and the pipeline then holds the stride of each buffer, not only the short one. A
	// device that reads each stride at the draw ignores both fields.
	StaticStrideMode bool
	// StaticStrides holds the stride of each vertex buffer with StaticStrideMode. Element i is the stride
	// of vertex buffer i in each draw of the pipeline when an attribute reads that buffer: 0 to 2048 and a
	// multiple of 4. A 0 is a stride as each other value, with which each vertex reads the same bytes, and
	// not a missing value. An element of a buffer that no attribute reads has no meaning.
	StaticStrides [maxVertexBuffers]int
}

// Compare functions of the depth and stencil tests. The numbers are the virgl numbers.
const (
	CompareNever    uint8 = iota // the test never passes
	CompareLess                  // the new value is less than the stored value
	CompareEqual                 // the new value equals the stored value
	CompareLEqual                // the new value is less than or equal to the stored value
	CompareGreater               // the new value is greater than the stored value
	CompareNotEqual              // the new value differs from the stored value
	CompareGEqual                // the new value is greater than or equal to the stored value
	CompareAlways                // the test always passes
)

// Stencil operations. The numbers are the virgl numbers.
const (
	StencilKeep     uint8 = iota // keep the stored value
	StencilZero                  // write 0
	StencilReplace               // write the reference
	StencilIncr                  // add 1, and stop at 255
	StencilDecr                  // subtract 1, and stop at 0
	StencilIncrWrap              // add 1, and wrap from 255 to 0
	StencilDecrWrap              // subtract 1, and wrap from 0 to 255
	StencilInvert                // invert each bit
)

// StencilFace is the stencil test of one face: a compare function and three stencil operations.
type StencilFace struct {
	Func        uint8 // compare function of the reference and the stored value, CompareNever to CompareAlways
	FailOp      uint8 // operation when the stencil test fails
	DepthFailOp uint8 // operation when the stencil test passes and the depth test fails
	PassOp      uint8 // operation when both tests pass
}

// DepthStencil is the depth and stencil state of a draw. The zero value turns off both tests and the
// depth write. The two faces share one reference, one value mask, and one write mask.
type DepthStencil struct {
	DepthTest   bool        // the depth test is on
	DepthWrite  bool        // a fragment that passes writes its depth
	DepthFunc   uint8       // compare function of the depth test
	StencilTest bool        // the stencil test is on
	Front, Back StencilFace // stencil test of the front and the back faces
	ReadMask    uint8       // mask of the reference and the stored value before the compare
	WriteMask   uint8       // bits of the stored value that an operation can change
	StencilRef  uint8       // reference of the stencil test
}

// DepthStencilClear selects the parts of a depth and stencil clear and holds their values.
type DepthStencilClear struct {
	Depth   bool    // set the depth of each texel to Z
	Stencil bool    // set the stencil of each texel to S
	Z       float32 // depth value, 0 to 1
	S       uint8   // stencil value
}

// Viewport maps clip space to the target.
type Viewport struct {
	X, Y       float32 // origin, -32768 to 32767
	W, H       float32 // size, 0 to 32768
	MinZ, MaxZ float32 // depth range, 0 to 1 with MinZ at most MaxZ
}

// VertexBuffer binds a buffer to one vertex buffer index. Direct3D 11 leaves the read of an element
// undefined that is not aligned to the size of its format or to 4 bytes, whichever is less. Each vertex
// format has at least 4 bytes, so the stride and the offset are multiples of 4.
type VertexBuffer struct {
	Buffer Buffer // source buffer, not nil
	Stride int    // bytes between two vertices, 0 to 2048 and a multiple of 4
	Offset int    // byte offset of the first vertex, 0 to 256 MiB and a multiple of 4
}

// Topology is the kind of primitive that the vertices of a draw form. The zero value is TopologyTriangles.
type Topology int

const (
	TopologyTriangles Topology = iota // three vertices form a triangle
	TopologyLines                     // two vertices form a line that is one pixel wide
	TopologyPoints                    // one vertex forms a point of one pixel
)

// DrawCall describes one draw into a target.
type DrawCall struct {
	Target        Texture          // render target, not nil
	Pipeline      Pipeline         // shaders and fixed state, not nil
	VertexBuffers []VertexBuffer   // at most 16
	IndexBuffer   Buffer           // nil for a draw without indexes
	IndexSize     int              // 2 or 4 when IndexBuffer is set; the largest index of the size ends a primitive
	IndexOffset   int              // byte offset of the first index
	VSConstants   []byte           // multiple of 16, at most 65536 bytes
	FSConstants   []byte           // multiple of 16, at most 65536 bytes
	Viewport      Viewport         // viewport of the draw
	Scissor       image.Rectangle  // scissor in rows of the target
	First, Count  int              // first vertex and vertex count
	BaseVertex    int              // added to each index; the caller keeps each sum at 0 or above
	Instances     int              // instances, 0 to 65536; 0 draws one instance, as 1 does
	Topology      Topology         // primitives that the vertices form
	VSTextures    []TextureBinding // slot i binds texture i and sampler i of the vertex shader, at most 16
	FSTextures    []TextureBinding // slot i binds texture i and sampler i of the fragment shader, at most 16
	DepthTarget   Texture          // depth and stencil target with UsageDepthStencil, or nil
	DepthStencil  DepthStencil     // tests of the draw; a test or the depth write needs DepthTarget
}

// TextureCopy describes a copy of a rectangle of texels from one color texture to another, without a
// filter and without a scale. ValidateCopyFormats gives the pairs of formats that a copy accepts.
type TextureCopy struct {
	Src, Dst  Texture         // two different textures, not nil
	SrcRect   image.Rectangle // source texels, not empty, inside 0 to 8192
	DstOrigin image.Point     // top left texel of the destination rectangle, which has the size of SrcRect
	FlipY     bool            // destination row i gets source row SrcRect.Max.Y-1-i, not SrcRect.Min.Y+i
}

// DstRect returns the destination rectangle of c: the size of SrcRect at DstOrigin.
func (c TextureCopy) DstRect() image.Rectangle {
	return image.Rectangle{Min: c.DstOrigin, Max: c.DstOrigin.Add(c.SrcRect.Size())}
}

// Buffer is a GPU buffer.
type Buffer interface {
	// Update copies p to the buffer at byte offset off.
	Update(off int, p []byte) error
	// Close releases the buffer.
	Close()
}

// Texture is a GPU texture.
type Texture interface {
	// Update copies p to the rectangle r. Stride is the row length of p in bytes.
	Update(r image.Rectangle, p []byte, stride int) error
	// Clear sets every texel to the color c.
	Clear(c [4]float32) error
	// ClearDepthStencil sets the parts of every texel that c selects. Only a texture with
	// UsageDepthStencil accepts it.
	ClearDepthStencil(c DepthStencilClear) error
	// Read returns the rectangle r with rows of stride bytes.
	Read(r image.Rectangle, stride int) ([]byte, error)
	// Close releases the texture.
	Close()
}

// Pipeline is a compiled shader pair with its fixed state.
type Pipeline interface {
	// Close releases the pipeline.
	Close()
}

// Device draws with one GPU adapter.
type Device interface {
	// AdapterName returns the name of the adapter.
	AdapterName() string
	// NewBuffer creates a buffer that matches the descriptor.
	NewBuffer(BufferDesc) (Buffer, error)
	// NewTexture creates a texture that matches the descriptor.
	NewTexture(TextureDesc) (Texture, error)
	// NewPipeline compiles the shaders of the descriptor.
	NewPipeline(PipelineDesc) (Pipeline, error)
	// Draw runs one draw call.
	Draw(DrawCall) error
	// CopyTexture copies the texels of the descriptor. Both rectangles must be inside their textures.
	CopyTexture(TextureCopy) error
	// ShaderLanguage returns the language of PipelineDesc.VertexSource and PipelineDesc.FragmentSource
	// that NewPipeline compiles. It does not change while the device is open.
	ShaderLanguage() ShaderLanguage
	// TextureMemoryBytes returns an estimate of the GPU memory of a texture of the descriptor on this
	// device. A limit on GPU memory counts it. It is at least TextureDesc.MemoryBytes, and it is larger
	// when the device stores a texel of the format in more bytes than Format.Size. The descriptor is
	// valid, and the call creates nothing.
	TextureMemoryBytes(TextureDesc) int
	// RequiresVertexBoundsCheck reports whether the caller must keep each vertex and each instance of a
	// draw inside its vertex buffer. A device that returns false reads zeros for an element outside
	// the buffer. A device that returns true gives no such promise, so its caller refuses a draw whose
	// indexes or instances read past a vertex buffer.
	RequiresVertexBoundsCheck() bool
	// Lost returns nil while the device works. After the GPU removed or reset the device, it returns an
	// error that names the reason. Lost runs on the goroutine of the device, like every other call.
	Lost() error
	// Close releases the device.
	Close()
}

// Validate reports whether d can create a buffer.
func (d BufferDesc) Validate() error {
	if err := validateRange("BufferDesc.Size", d.Size, 1, maxBufferBytes); err != nil {
		return err
	}
	if d.Usage == 0 {
		return errors.New("gpu3d: BufferDesc.Usage is 0, set at least one bit")
	}
	if d.Usage&^(UsageVertex|UsageIndex|UsageConstant) != 0 {
		return fmt.Errorf("gpu3d: BufferDesc.Usage %#x has a bit that a buffer cannot use", d.Usage)
	}
	return nil
}

// Validate reports whether d can create a texture.
func (d TextureDesc) Validate() error {
	if err := validateRange("TextureDesc.Width", d.Width, 1, maxTextureSide); err != nil {
		return err
	}
	if err := validateRange("TextureDesc.Height", d.Height, 1, maxTextureSide); err != nil {
		return err
	}
	allowed := UsageRenderTarget | UsageSampled
	switch {
	case d.Format.Depth():
		allowed = UsageDepthStencil | UsageSampled
	case !d.Format.Color():
		return fmt.Errorf("gpu3d: TextureDesc.Format %d is not a color format or a depth format", d.Format)
	}
	if d.Usage == 0 {
		return errors.New("gpu3d: TextureDesc.Usage is 0, set at least one bit")
	}
	if d.Usage&^allowed != 0 {
		return fmt.Errorf("gpu3d: TextureDesc.Usage %#x has a bit that a texture of format %d cannot use", d.Usage, d.Format)
	}
	texel := d.Format.Size()
	if size := d.Width * d.Height * texel; size > maxTextureBytes {
		return fmt.Errorf("gpu3d: TextureDesc.Width*Height*%d is %d bytes, the limit is %d", texel, size, maxTextureBytes)
	}
	return nil
}

// Validate reports whether d is a valid depth and stencil state.
// It validates the functions and the operations also when their test is off.
func (d DepthStencil) Validate() error {
	fields := []struct {
		field string
		value uint8
		max   uint8
	}{
		{"DepthStencil.DepthFunc", d.DepthFunc, CompareAlways},
		{"DepthStencil.Front.Func", d.Front.Func, CompareAlways},
		{"DepthStencil.Front.FailOp", d.Front.FailOp, StencilInvert},
		{"DepthStencil.Front.DepthFailOp", d.Front.DepthFailOp, StencilInvert},
		{"DepthStencil.Front.PassOp", d.Front.PassOp, StencilInvert},
		{"DepthStencil.Back.Func", d.Back.Func, CompareAlways},
		{"DepthStencil.Back.FailOp", d.Back.FailOp, StencilInvert},
		{"DepthStencil.Back.DepthFailOp", d.Back.DepthFailOp, StencilInvert},
		{"DepthStencil.Back.PassOp", d.Back.PassOp, StencilInvert},
	}
	for _, f := range fields {
		if err := validateRange(f.field, int(f.value), 0, int(f.max)); err != nil {
			return err
		}
	}
	return nil
}

// active reports whether d turns on a test or the depth write.
func (d DepthStencil) active() bool {
	return d.DepthTest || d.DepthWrite || d.StencilTest
}

// Validate reports whether c is a valid clear.
// It validates Z also when the depth part is off.
func (c DepthStencilClear) Validate() error {
	if !c.Depth && !c.Stencil {
		return errors.New("gpu3d: DepthStencilClear selects no part, set Depth or Stencil")
	}
	if math.IsNaN(float64(c.Z)) || math.IsInf(float64(c.Z), 0) {
		return fmt.Errorf("gpu3d: DepthStencilClear.Z %g is not finite", c.Z)
	}
	return validateFloat("DepthStencilClear.Z", c.Z, 0, 1)
}

// Validate reports whether s is a valid sampler state.
func (s SamplerDesc) Validate() error {
	wraps := []struct {
		field string
		value Wrap
	}{
		{"SamplerDesc.WrapS", s.WrapS},
		{"SamplerDesc.WrapT", s.WrapT},
		{"SamplerDesc.WrapR", s.WrapR},
	}
	for _, w := range wraps {
		if err := validateRange(w.field, int(w.value), 0, int(WrapMirrorRepeat)); err != nil {
			return err
		}
	}
	filters := []struct {
		field string
		value Filter
	}{
		{"SamplerDesc.MinFilter", s.MinFilter},
		{"SamplerDesc.MagFilter", s.MagFilter},
		{"SamplerDesc.MipFilter", s.MipFilter},
	}
	for _, f := range filters {
		if err := validateRange(f.field, int(f.value), 0, int(FilterLinear)); err != nil {
			return err
		}
	}
	finite := []struct {
		field string
		value float32
	}{
		{"SamplerDesc.LODBias", s.LODBias},
		{"SamplerDesc.MinLOD", s.MinLOD},
		{"SamplerDesc.MaxLOD", s.MaxLOD},
		{"SamplerDesc.Border", s.Border[0]},
		{"SamplerDesc.Border", s.Border[1]},
		{"SamplerDesc.Border", s.Border[2]},
		{"SamplerDesc.Border", s.Border[3]},
	}
	for _, f := range finite {
		if math.IsNaN(float64(f.value)) || math.IsInf(float64(f.value), 0) {
			return fmt.Errorf("gpu3d: %s %g is not finite", f.field, f.value)
		}
	}
	if err := validateFloat("SamplerDesc.LODBias", s.LODBias, minLODBias, maxLODBias); err != nil {
		return err
	}
	if s.MinLOD > s.MaxLOD {
		return fmt.Errorf("gpu3d: SamplerDesc.MinLOD %g is above SamplerDesc.MaxLOD %g", s.MinLOD, s.MaxLOD)
	}
	return nil
}

// validateTextures returns an error when a list of texture bindings is too long or a bound slot has a
// bad sampler. An empty slot is not read, so its sampler is not validated.
func validateTextures(field string, list []TextureBinding) error {
	if len(list) > maxTextureSlots {
		return fmt.Errorf("gpu3d: %s has %d entries, the limit is %d", field, len(list), maxTextureSlots)
	}
	for i, b := range list {
		if b.Texture == nil {
			continue
		}
		if err := b.Sampler.Validate(); err != nil {
			return fmt.Errorf("gpu3d: %s[%d].Sampler: %w", field, i, err)
		}
	}
	return nil
}

// Validate reports whether a is a valid vertex attribute.
func (a Attribute) Validate() error {
	if err := validateRange("Attribute.Slot", a.Slot, 0, maxAttributeSlot); err != nil {
		return err
	}
	if err := validateRange("Attribute.Buffer", a.Buffer, 0, maxAttributeBuffer); err != nil {
		return err
	}
	if err := validateAligned("Attribute.Offset", a.Offset, maxAttributeOffset); err != nil {
		return err
	}
	if !a.Format.Vertex() {
		return fmt.Errorf("gpu3d: Attribute.Format %d is not a vertex format", a.Format)
	}
	return validateRange("Attribute.Divisor", a.Divisor, 0, maxDivisor)
}

// Validate reports whether b is a valid blend state.
// It reads the factors and operations only when Enable is true.
func (b Blend) Validate() error {
	if err := validateRange("Blend.WriteMask", int(b.WriteMask), 0, maxBlendMask); err != nil {
		return err
	}
	if !b.Enable {
		return nil
	}
	factors := []struct {
		field string
		value uint8
	}{
		{"Blend.SrcRGB", b.SrcRGB},
		{"Blend.DstRGB", b.DstRGB},
		{"Blend.SrcA", b.SrcA},
		{"Blend.DstA", b.DstA},
	}
	for _, f := range factors {
		if err := validateBlendFactor(f.field, f.value); err != nil {
			return err
		}
	}
	ops := []struct {
		field string
		value uint8
	}{
		{"Blend.OpRGB", b.OpRGB},
		{"Blend.OpA", b.OpA},
	}
	for _, op := range ops {
		if err := validateRange(op.field, int(op.value), 0, maxBlendOp); err != nil {
			return err
		}
	}
	return nil
}

// Validate reports whether p can create a pipeline.
func (p PipelineDesc) Validate() error {
	if err := validateShader("PipelineDesc.VertexSource", p.VertexSource); err != nil {
		return err
	}
	if err := validateShader("PipelineDesc.FragmentSource", p.FragmentSource); err != nil {
		return err
	}
	if err := validateEntry("PipelineDesc.VertexEntry", p.VertexEntry); err != nil {
		return err
	}
	if err := validateEntry("PipelineDesc.FragmentEntry", p.FragmentEntry); err != nil {
		return err
	}
	if len(p.Attributes) > maxAttributes {
		return fmt.Errorf("gpu3d: PipelineDesc.Attributes has %d entries, the limit is %d", len(p.Attributes), maxAttributes)
	}
	var used uint16 // bit n is set when slot n is taken
	for _, a := range p.Attributes {
		if err := a.Validate(); err != nil {
			return err
		}
		bit := uint16(1) << a.Slot
		if used&bit != 0 {
			return fmt.Errorf("gpu3d: Attribute.Slot %d is used by two attributes", a.Slot)
		}
		used |= bit
	}
	if err := validateBufferDivisors(p.Attributes); err != nil {
		return err
	}
	if err := p.Blend.Validate(); err != nil {
		return err
	}
	if p.TargetFormat != FormatUnknown && !p.TargetFormat.Color() {
		return fmt.Errorf("gpu3d: PipelineDesc.TargetFormat %d is not a color format", p.TargetFormat)
	}
	if err := validateRange("PipelineDesc.Topology", int(p.Topology), int(TopologyTriangles), int(TopologyPoints)); err != nil {
		return err
	}
	for i, stride := range p.StaticStrides {
		if stride == 0 {
			continue
		}
		if !p.StaticStrideMode {
			return fmt.Errorf("gpu3d: PipelineDesc.StaticStrides[%d] is %d without PipelineDesc.StaticStrideMode", i, stride)
		}
		if err := validateStaticStride(fmt.Sprintf("PipelineDesc.StaticStrides[%d]", i), stride); err != nil {
			return err
		}
	}
	return validateRange("PipelineDesc.CullFace", int(p.CullFace), 0, maxCullFace)
}

// validateStaticStride returns an error when a static stride is outside 0 to maxVertexStride or not a
// multiple of vertexAlign.
func validateStaticStride(field string, stride int) error {
	if stride < 0 || stride > maxVertexStride {
		return fmt.Errorf("gpu3d: %s %d is outside 0 to %d", field, stride, maxVertexStride)
	}
	if stride%vertexAlign != 0 {
		return fmt.Errorf("gpu3d: %s %d is not a multiple of %d", field, stride, vertexAlign)
	}
	return nil
}

// validateBufferDivisors returns an error when two attributes of one vertex buffer have two divisors. The
// input assembler steps a buffer once for each vertex or once for each d instances, not both.
// Validate has verified each buffer index.
func validateBufferDivisors(attrs []Attribute) error {
	var divisor [maxAttributeBuffer + 1]int
	var seen uint16 // bit n is set when an attribute reads buffer n
	for _, a := range attrs {
		bit := uint16(1) << a.Buffer
		if seen&bit != 0 && divisor[a.Buffer] != a.Divisor {
			return fmt.Errorf("gpu3d: Attribute.Divisor %d of slot %d differs from the divisor %d of another attribute of buffer %d",
				a.Divisor, a.Slot, divisor[a.Buffer], a.Buffer)
		}
		seen |= bit
		divisor[a.Buffer] = a.Divisor
	}
	return nil
}

// Validate reports whether v is a valid viewport.
func (v Viewport) Validate() error {
	finite := []struct {
		field string
		value float32
	}{
		{"Viewport.X", v.X},
		{"Viewport.Y", v.Y},
		{"Viewport.W", v.W},
		{"Viewport.H", v.H},
		{"Viewport.MinZ", v.MinZ},
		{"Viewport.MaxZ", v.MaxZ},
	}
	for _, f := range finite {
		if math.IsNaN(float64(f.value)) || math.IsInf(float64(f.value), 0) {
			return fmt.Errorf("gpu3d: %s %g is not finite", f.field, f.value)
		}
	}
	if err := validateFloat("Viewport.X", v.X, minViewportOrigin, maxViewportOrigin); err != nil {
		return err
	}
	if err := validateFloat("Viewport.Y", v.Y, minViewportOrigin, maxViewportOrigin); err != nil {
		return err
	}
	if err := validateFloat("Viewport.W", v.W, 0, maxViewportSide); err != nil {
		return err
	}
	if err := validateFloat("Viewport.H", v.H, 0, maxViewportSide); err != nil {
		return err
	}
	if err := validateFloat("Viewport.MinZ", v.MinZ, 0, 1); err != nil {
		return err
	}
	if err := validateFloat("Viewport.MaxZ", v.MaxZ, 0, 1); err != nil {
		return err
	}
	if v.MinZ > v.MaxZ {
		return fmt.Errorf("gpu3d: Viewport.MinZ %g is above Viewport.MaxZ %g", v.MinZ, v.MaxZ)
	}
	// Each field is inside its own range now, so the sums cannot overflow.
	if v.X+v.W > maxViewportEnd {
		return fmt.Errorf("gpu3d: Viewport.X %g plus Viewport.W %g is above %d", v.X, v.W, maxViewportEnd)
	}
	if v.Y+v.H > maxViewportEnd {
		return fmt.Errorf("gpu3d: Viewport.Y %g plus Viewport.H %g is above %d", v.Y, v.H, maxViewportEnd)
	}
	return nil
}

// Validate reports whether b is a valid vertex buffer binding.
func (b VertexBuffer) Validate() error {
	if b.Buffer == nil {
		return errors.New("gpu3d: VertexBuffer.Buffer is nil")
	}
	if err := validateAligned("VertexBuffer.Stride", b.Stride, maxVertexStride); err != nil {
		return err
	}
	return validateAligned("VertexBuffer.Offset", b.Offset, maxVertexOffset)
}

// validateAligned returns an error when v is outside 0 to largest, or when it is not a multiple of
// vertexAlign.
func validateAligned(field string, v, largest int) error {
	if err := validateRange(field, v, 0, largest); err != nil {
		return err
	}
	if v%vertexAlign != 0 {
		return fmt.Errorf("gpu3d: %s %d is not a multiple of %d", field, v, vertexAlign)
	}
	return nil
}

// Validate reports whether c is a valid draw. It detects a nil
// interface only. A typed nil that is stored in an interface passes.
func (c DrawCall) Validate() error {
	if c.Target == nil {
		return errors.New("gpu3d: DrawCall.Target is nil")
	}
	if c.Pipeline == nil {
		return errors.New("gpu3d: DrawCall.Pipeline is nil")
	}
	if len(c.VertexBuffers) > maxVertexBuffers {
		return fmt.Errorf("gpu3d: DrawCall.VertexBuffers has %d entries, the limit is %d", len(c.VertexBuffers), maxVertexBuffers)
	}
	for _, vb := range c.VertexBuffers {
		if err := vb.Validate(); err != nil {
			return err
		}
	}
	if c.IndexBuffer != nil && c.IndexSize != 2 && c.IndexSize != 4 {
		return fmt.Errorf("gpu3d: DrawCall.IndexSize %d is not 2 or 4", c.IndexSize)
	}
	if err := validateRange("DrawCall.IndexOffset", c.IndexOffset, 0, maxIndexOffset); err != nil {
		return err
	}
	if c.IndexBuffer != nil && c.IndexOffset%c.IndexSize != 0 {
		return fmt.Errorf("gpu3d: DrawCall.IndexOffset %d is not a multiple of DrawCall.IndexSize %d", c.IndexOffset, c.IndexSize)
	}
	if err := validateConstants("DrawCall.VSConstants", c.VSConstants); err != nil {
		return err
	}
	if err := validateConstants("DrawCall.FSConstants", c.FSConstants); err != nil {
		return err
	}
	if err := validateTextures("DrawCall.VSTextures", c.VSTextures); err != nil {
		return err
	}
	if err := validateTextures("DrawCall.FSTextures", c.FSTextures); err != nil {
		return err
	}
	if err := c.Viewport.Validate(); err != nil {
		return err
	}
	if err := validateScissor(c.Scissor); err != nil {
		return err
	}
	if err := c.validateDepth(); err != nil {
		return err
	}
	if err := validateRange("DrawCall.Topology", int(c.Topology), int(TopologyTriangles), int(TopologyPoints)); err != nil {
		return err
	}
	if err := validateRange("DrawCall.Count", c.Count, 0, maxDrawCount); err != nil {
		return err
	}
	if err := validateRange("DrawCall.First", c.First, 0, maxFirstPlusCount); err != nil {
		return err
	}
	// The subtraction cannot overflow, because Count is at most maxDrawCount here.
	if c.First > maxFirstPlusCount-c.Count {
		return fmt.Errorf("gpu3d: DrawCall.First %d plus DrawCall.Count %d is above %d", c.First, c.Count, maxFirstPlusCount)
	}
	if err := validateRange("DrawCall.Instances", c.Instances, 0, maxInstances); err != nil {
		return err
	}
	// The product can reach 2^40, which an int of 32 bits does not hold.
	if n := int64(c.Count) * int64(max(c.Instances, 1)); n > maxDrawCount {
		return fmt.Errorf("gpu3d: DrawCall.Count %d times DrawCall.Instances %d is %d, above %d", c.Count, c.Instances, n, maxDrawCount)
	}
	return validateRange("DrawCall.BaseVertex", c.BaseVertex, -maxBaseVertex, maxBaseVertex)
}

// validateDepth returns an error when the depth target or the depth and stencil state is not valid.
// A test or the depth write needs a depth target, and the depth target is not the color target.
func (c DrawCall) validateDepth() error {
	if err := c.DepthStencil.Validate(); err != nil {
		return err
	}
	if c.DepthTarget == nil {
		if c.DepthStencil.active() {
			return errors.New("gpu3d: DrawCall.DepthStencil turns on a test or the depth write, and DrawCall.DepthTarget is nil")
		}
		return nil
	}
	if c.DepthTarget == c.Target {
		return errors.New("gpu3d: DrawCall.DepthTarget is the color target")
	}
	return nil
}

// Validate reports whether c is a valid copy. It refuses a nil texture, one texture as the source and
// the destination, an empty SrcRect, and a rectangle outside 0 to 8192. The device compares the
// rectangles with the sizes of the textures.
func (c TextureCopy) Validate() error {
	if c.Src == nil {
		return errors.New("gpu3d: TextureCopy.Src is nil")
	}
	if c.Dst == nil {
		return errors.New("gpu3d: TextureCopy.Dst is nil")
	}
	if c.Dst == c.Src {
		return errors.New("gpu3d: TextureCopy.Dst is TextureCopy.Src")
	}
	r := c.SrcRect
	if r.Min.X >= r.Max.X || r.Min.Y >= r.Max.Y {
		return fmt.Errorf("gpu3d: TextureCopy.SrcRect %v is empty", r)
	}
	if r.Min.X < 0 || r.Min.Y < 0 || r.Max.X > maxTextureSide || r.Max.Y > maxTextureSide {
		return fmt.Errorf("gpu3d: TextureCopy.SrcRect %v is outside 0 to %d", r, maxTextureSide)
	}
	// The size of SrcRect is at most maxTextureSide now, so the sum cannot overflow.
	o, size := c.DstOrigin, r.Size()
	if o.X < 0 || o.Y < 0 || o.X > maxTextureSide-size.X || o.Y > maxTextureSide-size.Y {
		return fmt.Errorf("gpu3d: TextureCopy.DstOrigin %v with the size %v is outside 0 to %d", o, size, maxTextureSide)
	}
	return nil
}

// ValidateCopyFormats reports whether a copy from a texture of format src to a texture of format dst
// is valid. A copy keeps the format, or it copies between FormatRGBA8, FormatBGRA8, FormatRGBX8, and
// FormatBGRX8. A copy from an X format to an A format is not valid, because the X byte is not a color.
func ValidateCopyFormats(src, dst Format) error {
	if !src.Color() {
		return fmt.Errorf("gpu3d: copy source format %d is not a color format", src)
	}
	if !dst.Color() {
		return fmt.Errorf("gpu3d: copy destination format %d is not a color format", dst)
	}
	if src == dst {
		return nil
	}
	if !byteRGBA(src) || !byteRGBA(dst) {
		return fmt.Errorf("gpu3d: a copy from format %d to format %d is not supported", src, dst)
	}
	if unusedAlpha(src) && !unusedAlpha(dst) {
		return fmt.Errorf("gpu3d: a copy from format %d to format %d writes alpha from an unused byte", src, dst)
	}
	return nil
}

// byteRGBA reports whether f holds four bytes of R, G, B, and A or X, in one of the two byte orders.
func byteRGBA(f Format) bool {
	switch f {
	case FormatRGBA8, FormatBGRA8, FormatRGBX8, FormatBGRX8:
		return true
	}
	return false
}

// unusedAlpha reports whether the alpha byte of f is an unused X byte.
func unusedAlpha(f Format) bool {
	return f == FormatRGBX8 || f == FormatBGRX8
}

// validateRange returns an error that names field when v is outside lo to hi.
func validateRange(field string, v, lo, hi int) error {
	if v < lo || v > hi {
		return fmt.Errorf("gpu3d: %s %d is outside %d to %d", field, v, lo, hi)
	}
	return nil
}

// validateFloat returns an error that names field when v is outside lo to hi.
// The caller confirms that v is finite.
func validateFloat(field string, v, lo, hi float32) error {
	if v < lo || v > hi {
		return fmt.Errorf("gpu3d: %s %g is outside %g to %g", field, v, lo, hi)
	}
	return nil
}

// validateShader returns an error when a shader source is empty or too large. A source that starts with the
// magic number of SPIR-V is a module with the limit MaxSPIRVBytes, and each other source is a text with the
// limit MaxShaderBytes. The error holds no byte of the source.
func validateShader(field, text string) error {
	if text == "" {
		return fmt.Errorf("gpu3d: %s is empty", field)
	}
	limit := MaxShaderBytes
	if IsSPIRV(text) {
		limit = MaxSPIRVBytes
	}
	if len(text) > limit {
		return fmt.Errorf("gpu3d: %s has %d bytes, the limit is %d", field, len(text), limit)
	}
	return nil
}

// validateEntry returns an error when name is not an entry point name. A name has 1 to maxEntryBytes
// bytes of ASCII letters, digits, and underscores, and it does not start with a digit.
func validateEntry(field, name string) error {
	if name == "" {
		return fmt.Errorf("gpu3d: %s is empty", field)
	}
	if len(name) > maxEntryBytes {
		return fmt.Errorf("gpu3d: %s has %d bytes, the limit is %d", field, len(name), maxEntryBytes)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !(isDigit && i > 0) {
			return fmt.Errorf("gpu3d: %s %q is not an entry point name", field, name)
		}
	}
	return nil
}

// validateBlendFactor returns an error when f is not an accepted
// single-source virgl blend factor.
func validateBlendFactor(field string, f uint8) error {
	if (f >= 1 && f <= 8) || (f >= 0x11 && f <= 0x15) || f == 0x17 || f == 0x18 {
		return nil
	}
	switch f {
	case 9, 10, 0x19, 0x1a:
		return fmt.Errorf("gpu3d: %s %#x is a two-source factor, which is not accepted", field, f)
	}
	return fmt.Errorf("gpu3d: %s %#x is not an accepted blend factor", field, f)
}

// validateConstants returns an error when a constant block is not a
// multiple of 16 bytes or is larger than the limit.
func validateConstants(field string, b []byte) error {
	if len(b)%16 != 0 {
		return fmt.Errorf("gpu3d: %s has %d bytes, which is not a multiple of 16", field, len(b))
	}
	if len(b) > maxConstBytes {
		return fmt.Errorf("gpu3d: %s has %d bytes, the limit is %d", field, len(b), maxConstBytes)
	}
	return nil
}

// validateScissor returns an error when r is not a valid scissor rectangle.
func validateScissor(r image.Rectangle) error {
	if r.Min.X < 0 || r.Min.Y < 0 {
		return fmt.Errorf("gpu3d: DrawCall.Scissor min %v is negative", r.Min)
	}
	if r.Min.X > r.Max.X || r.Min.Y > r.Max.Y {
		return fmt.Errorf("gpu3d: DrawCall.Scissor min %v is above max %v", r.Min, r.Max)
	}
	if r.Max.X > maxScissorSide || r.Max.Y > maxScissorSide {
		return fmt.Errorf("gpu3d: DrawCall.Scissor max %v is above %d", r.Max, maxScissorSide)
	}
	return nil
}
