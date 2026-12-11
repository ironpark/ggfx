# Shaders

ggfx shaders are written in [WGSL](https://www.w3.org/TR/WGSL/) and compiled
with [gogpu/naga](https://github.com/gogpu/naga), a pure Go port of wgpu's
shader translator. One source is translated to MSL for Metal, HLSL for
DirectX, SPIR-V for Vulkan, and GLSL for OpenGL and WebGL.

A shader source is a fragment function plus, optionally, one uniform block.
ggfx prepends a prelude that declares the vertex stage, the fragment entry
point, the source textures and the helper functions below.

```wgsl
struct Uniforms {
	center: vec2f,
	radius: f32,
	tint: vec4f,
}
@group(1) @binding(0) var<uniform> u: Uniforms;

fn fragment(v: Vertex) -> vec4f {
	let d = length(v.src_pos - u.center) - u.radius;
	return u.tint * (1.0 - smoothstep(-0.5, 0.5, d)) * src0_at(v.src_pos);
}
```

```go
s, err := ggfx.NewShader([]byte(src))
u := s.NewUniforms()
u.SetSlice("center", []float32{8, 8})
u.Set("radius", float32(6))
u.SetSlice("tint", []float32{1, 0, 0, 1})

op := &ggfx.DrawRectShaderOptions{Uniforms: u}
op.Images[0] = img
dst.DrawRectShader(16, 16, s, op)
```

## The fragment function

`fn fragment(v: Vertex) -> vec4f` is required. It returns a premultiplied
alpha color. `Vertex` is:

| Member | Type | Meaning |
|---|---|---|
| `position` | `vec4f` | The fragment's position on the destination texture, in pixels. |
| `src_pos` | `vec2f` | The corresponding position on source texture 0, in pixels. |
| `color` | `vec4f` | The interpolated vertex color, or the color scale of `DrawRectShader`. |
| `custom` | `vec4f` | The interpolated custom vertex values. |

Do not declare `@vertex` or `@fragment` entry points; the prelude owns them.

## Uniforms

Declare at most one uniform variable, at `@group(1) @binding(0)`. `Shader.NewUniforms`
returns a zeroed `*ggfx.Uniforms` block laid out as the shader reads it, and its typed setters
write each value directly into the block with no map lookup or reflection. Pass the block via
`DrawRectShaderOptions.Uniforms` or `DrawTrianglesShaderOptions.Uniforms`.

```go
u := s.NewUniforms()
u.SetSlice("center", []float32{8, 8})
u.Set("radius", float32(6))
u.SetSlice("tint", []float32{1, 0, 0, 1})

op := &ggfx.DrawRectShaderOptions{Uniforms: u}
op.Images[0] = img
dst.DrawRectShader(16, 16, s, op)
```

Its struct members (or the variable name itself for a bare vector, matrix, or array) are the
names passed to the setters:

- `Set` writes one scalar (`int`, `int32`, `uint32`, `float32`, or `float64`).
- `SetSlice` writes a slice flattened in WGSL order: vector components, matrix columns then
  rows, array elements.
- `SetBool` writes a Go `bool` as `0` or `1` (`bool` is not host-shareable in WGSL; declare
  `i32` or `u32` in the shader).
- `Reset` zeroes every uniform in the block.

Rules and guarantees:

- An integer or a `bool` converts to a float uniform; passing a float for an integer uniform
  panics.
- A value stays in the block until it is set again or `Reset` is called. A member never set is
  zero.
- Passing `options == nil` or `options.Uniforms == nil` for a shader that declares a uniform
  block supplies all-zero values for every declared uniform.
- A name the shader does not declare, a value with the wrong number of elements, or drawing
  with another shader's `*Uniforms` block panics.
- A draw copies the block before it returns, so the block may be mutated for the next draw
  right away. A `*Uniforms` block is not safe for concurrent use.

### Size and nesting limits

Local shaders compiled with `NewShader` (`shader.Compile`) enforce generous
anti-pathological bounds so valid hardware shaders keep working:

- User uniform block: at most 1 MiB (padded to a 16-byte multiple). Note that
  for portability across all graphics APIs, OpenGL 3.3 / OpenGL ES 3.0 /
  WebGL 2 / Vulkan guarantee only 16 KiB uniform blocks (`GL_MAX_UNIFORM_BLOCK_SIZE`
  / `maxUniformBufferRange`), and Direct3D 11/12 constant buffers are capped at
  64 KiB.
- Constant-sized aggregates (`var<private>` globals, function locals, arguments,
  return values, constants, and composite/zero-value expressions): at most
  16 MiB per aggregate and 64 MiB combined across a module.
- Composite struct/array nesting depth: at most 32 (pointer types do not count
  toward composite nesting depth).

Untrusted shaders (such as remote streams compiled via `shader.CompileUntrusted`)
enforce strict portability and codegen limits:

- User uniform block: at most 16 KiB (16,384 bytes, or 1,024 `vec4f`, padded to
  a 16-byte multiple).
- Constant-sized aggregates: at most 64 KiB (and 65,536 scalar elements) per
  aggregate, and at most 1 MiB (and 1,048,576 scalar elements) combined across a
  module.
- Composite struct/array nesting depth: at most 32.
- Texture loads are bounds-checked in the generated code on Metal, Vulkan
  (SPIR-V) and desktop GLSL 4.30+; Direct3D already returns zero for
  out-of-range loads. GLSL 3.30 and GLSL ES 3.00 (WebGL) cannot express the
  check, so there an out-of-range `src*_unsafe_at` read stays undefined.

## Source images

Up to four source images are bound. Positions are in pixels of the texture
an image lives on, which is why the helpers exist; a shader never sees
normalized coordinates.

| Helper | Meaning |
|---|---|
| `src0_at(pos)` … `src3_at(pos)` | The color at `pos` on source texture N, or transparent black outside source image N. |
| `src0_unsafe_at(pos)` … | The same without the region check. Reading outside the texture is undefined. |
| `src1_at_from_src0(pos)` …, `src1_unsafe_at_from_src0(pos)` … | Like the above, with `pos` in pixels of source texture 0, as `v.src_pos` is. |
| `src0_origin()` …, `src0_size()` … | The origin and size of source image N on its texture. |
| `src0_texture_size()` …, `src_texture_size()` | The size of source texture N; the second is texture 0. |
| `dst_origin()`, `dst_size()`, `dst_texture_size()` | The same for the destination. |
| `front_facing()` | Whether the fragment belongs to a front-facing (clockwise on screen) triangle. |

A source image of `PixelFormatAlpha` reads as premultiplied white of its alpha, `(a, a, a, a)`,
and a destination of that format keeps the red channel of what `fragment` returns.

Texture reads are `textureLoad` at integer pixel coordinates; there is no
sampler. Linear filtering is done by the built-in shaders in WGSL, and a
custom shader can do the same.

## Translation

The prelude binds the internal uniform block at `@group(0) @binding(0)` and
the source textures at `@group(0) @binding(1..4)`. User shaders may only bind
at most one uniform variable at `@group(1) @binding(0)` and may not have
reachable extra textures, samplers, storage buffers, or other resource bindings
(only unbound `var<private>` globals are allowed in addition to the uniform
block; unused globals are compacted away before validation).
Each driver maps these onto its API: Metal buffers 1 and 2 and textures 0..3,
HLSL registers `b0`, `b1` and `t0`..`t3`, SPIR-V descriptor bindings for Vulkan,
and GLSL uniform blocks and samplers looked up by name.
Uniform values are laid out on the host following WGSL's uniform address
space rules, which every backend honors, so no driver reorders them.

Shader model 5.0 is required on DirectX (feature level 11.0), GLSL 3.30 on
desktop OpenGL and GLSL ES 3.00 on WebGL 2.

## 3D shaders

`NewShader3D` compiles a WGSL shader with custom vertex and fragment stages for
3D rendering, depth testing, and face culling. 3D shaders are drawn with
`Image.DrawTrianglesShader` (passing `DrawRectShader` a 3D shader panics).
Vertices are packed into `ggfx.Vertex` with `ggfx.Vertex3D(pos, normal, uv, color)`.

A 3D shader must define both `fn vertex(v: Vertex3D) -> VertexOut3D` and
`fn fragment(v: Fragment3D) -> vec4f` (without `@vertex` or `@fragment`
attributes). The 3D prelude defines:

| Struct | Members |
|---|---|
| `Vertex3D` | `position: vec3f`, `normal: vec3f`, `uv: vec2f`, `color: vec4f` |
| `VertexOut3D` | `clip_pos: vec4f`, `world_pos: vec3f`, `world_norm: vec3f`, `uv: vec2f`, `color: vec4f`, `extra: vec4f` |
| `Fragment3D` | `position: vec4f`, `world_pos: vec3f`, `world_norm: vec3f`, `uv: vec2f`, `color: vec4f`, `extra: vec4f` |

In `Fragment3D`, `position` is the backend's native `@builtin(position)`
fragment coordinate (`xy` in destination texture pixels, `z` window depth,
`w` reciprocal clip `w`). Note that `position.y` follows the backend's native
framebuffer orientation.

### Clip-space and winding conventions

`vertex` returns `clip_pos` in a single backend-independent clip space:

- **Depth range**: `z` in `[0, w]` (NDC `[0, 1]`, matching Metal, Direct3D, and
  Vulkan). On OpenGL and WebGL, the prelude automatically remaps `z` to `[-w, w]`.
- **Vertical axis**: Y-up (`+1` at the top of the destination region, `-1` at
  the bottom). The prelude automatically maps `clip_pos` into the destination
  image or sub-image region and flips Y for each backend's render target.
- **Front-facing winding**: counter-clockwise (CCW) triangles in Y-up NDC are
  front-facing, matching `front_facing()` and `CullMode` (`CullNone`,
  `CullBack`, `CullFront`).

### 3D texture sampling helpers

In addition to the pixel-coordinate helpers above, the 3D prelude provides
normalized `[0, 1]` UV bilinear sampling helpers and texture presence queries
for each source slot `N` (`0`…`3`):

| Helper | Meaning |
|---|---|
| `sample_srcN(uv)` | Bilinearly samples source image `N` at normalized `uv` with repeat wrapping (transparent black if unbound). |
| `sample_srcN_clamp(uv)` | Bilinearly samples source image `N` at normalized `uv` with clamp-to-edge wrapping (transparent black if unbound). |
| `srcN_has_texture()` | Reports whether source image `N` is bound (`Images[N] != nil`). |

Source textures are bound only to the fragment stage. Calling any texture read
helper (or referencing `ggfx_srcN`) from `vertex` or a helper reachable from
`vertex` is rejected at compile time by `NewShader3D`.

### Depth buffers and render state

Create a render target with a 32-bit float depth buffer (`D32F`) using
`NewImageWithOptions(bounds, &NewImageOptions{Depth: true})`. Depth-backed
images are unmanaged (never placed on an internal texture atlas) and their
depth attachment is included in GPU memory accounting.

- `Image.ClearDepth(depth)` resets the depth buffer to `depth` in `[0, 1]`
  (values outside `[0, 1]` are clamped to `[0, 1]`, and `NaN` is treated as
  `1.0`). On a `SubImage`, `ClearDepth` clears only the sub-image's bounds and
  preserves depth outside them; on an empty, disposed, or non-depth image it is
  a no-op.
- `DrawTrianglesShaderOptions.DepthTest` (`DepthNone`, `DepthLess`,
  `DepthLessEqual`, `DepthGreater`, `DepthGreaterEqual`, `DepthEqual`,
  `DepthAlways`), `DepthWrite`, and `CullMode` control depth testing, depth
  writes, and face culling per draw.
- Setting `DepthTest != DepthNone` or `DepthWrite == true` with a 2D shader
  (`NewShader`) panics in `DrawTrianglesShader`; depth testing and writing
  require a 3D shader (`NewShader3D`).

### Supported backends

3D shaders, depth buffers, and `RenderState` are supported on:

- Go drivers:
  - Metal (macOS `arm64` and `amd64`)
  - OpenGL 3.3 / OpenGL ES 3.0 / WebGL 2
  - Direct3D 11 and Direct3D 12 (Windows `amd64`, `arm64`, and `386`)
- Native Zig driver (`zigdriver`, C ABI v3):
  - Metal (macOS `arm64` and `amd64`)
  - Direct3D 12 (Windows `amd64` and `arm64`)
  - Vulkan (Linux `amd64` and `arm64`, gated on physical-device support for
    `VK_FORMAT_D32_SFLOAT` depth-stencil attachments)

They are not supported by the `remote` driver, which rejects 3D shaders, depth
images, and non-zero `RenderState` with explicit errors.
