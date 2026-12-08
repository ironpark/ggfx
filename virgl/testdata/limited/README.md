# Limited recordings

This directory holds Mesa streams that were recorded with the capability set of this server. The set is `Caps("ggfx")` in `virgl/caps.go`. Mesa chooses commands, formats, and shader text from the capabilities that the server reports. The first recording in `virgl/testdata` used the capabilities of `virglrenderer`, which are larger. The decoder must run the streams that Mesa sends to this server. `probe.stream` is the one exception: it used the capabilities of `virgl_test_server`. Section "Probe" gives the reason.

## Files

| File | Content |
| :--- | :--- |
| `caps_v2.bin` | Set 2 of `Caps("ggfx")`, 1384 bytes. The recorder sends it as the reply to GET_CAPS2. |
| `clear.stream` | Stream of a run that clears the framebuffer and draws no triangle. |
| `triangle.stream` | Stream of a run that clears the framebuffer and draws one triangle. |
| `triangle.txt` | Output of the triangle program over the recorder. |
| `scene.stream` | Stream of a run that draws the scene of section "Scene" below. |
| `scene.txt` | Output of the scene over the recorder. |
| `scene_llvmpipe.txt` | Output of the scene on llvmpipe in the same guest. |
| `texture.stream` | Stream of a run that draws the texture scene of section "Texture scene" below. |
| `texture.txt` | Output of the texture scene over the recorder. |
| `texture_llvmpipe.txt` | Output of the texture scene on llvmpipe in the same guest. |
| `probe.stream` | Stream of the probe program `record/probe.c`, recorded with the capabilities of `virgl_test_server`. |
| `probe.txt` | Output of the probe over the recorder. It names each step. |

`TestCapsFile` compares `caps_v2.bin` with the code. `TestLimitedRecordings` counts the commands, the objects, and the messages of `clear.stream`, `triangle.stream`, `scene.stream`, and `texture.stream`. It also compares their capability replies with the code. `TestDrawScene` replays `scene.stream` on each device, and `TestTextureStream` replays `texture.stream`. `TestSamplerFieldPositions` decodes the objects of `probe.stream` and finds the fields of section "Field positions".

## Command

```text
CAPS=<path of caps_v2.bin> RUNGV=<path to rungv> GVX_CACHE_DIR=<layer cache directory> bash virgl/testdata/record/run.sh <destination directory>
```

The script replaces the body of the reply to GET_CAPS2 with `caps_v2.bin`. It replaces the body of the reply to GET_CAPS with the first 308 bytes of the same file. The probe run is an exception: the recorder sends the replies of `virgl_test_server` to it. Copy `clear.stream`, `triangle.stream`, `triangle.txt`, `scene.stream`, `scene.txt`, and `scene_llvmpipe.txt` from the destination directory into this directory. Also copy `texture.stream`, `texture.txt`, `texture_llvmpipe.txt`, `probe.stream`, and `probe.txt`. Do not copy `llvmpipe.txt`.

## Versions

| Component | Version |
| :--- | :--- |
| Debian image | `debian:trixie` |
| Mesa (`libgl1-mesa-dri`, `mesa-libgallium`) | 25.0.7-2+deb13u1 |
| virgl-server (`virgl_test_server`) | 1.1.0-2 |
| virglrenderer (`libvirglrenderer1`) | 1.1.0-2 |
| LLVM (`libllvm19`) | 1:19.1.7-3+b1 |
| gcc (`gcc-14`) | 14.2.0-19 |

## Renderer

The triangle program prints these strings:

```text
GL_RENDERER: virgl (ggfx)
GL_VERSION: OpenGL ES 2.0 Mesa 25.0.7-2+deb13u1
```

The first recording reports `OpenGL ES 3.2`. The five pixels of `triangle.txt` equal the pixels of `llvmpipe.txt` from the first recording. The pixel at (2, 2) is `51 102 153 255`, which is the clear color.

## Commands in each stream

The table counts each command number with `proto.Next`. The names come from `virgl_protocol.h`. The counts come from the SUBMIT_CMD messages.

| Number | Command | clear.stream | triangle.stream |
| ---: | :--- | ---: | ---: |
| 1 | CREATE_OBJECT | 3 | 7 |
| 2 | BIND_OBJECT | 0 | 4 |
| 4 | SET_VIEWPORT_STATE | 0 | 1 |
| 5 | SET_FRAMEBUFFER_STATE | 1 | 1 |
| 6 | SET_VERTEX_BUFFERS | 0 | 1 |
| 7 | CLEAR | 1 | 1 |
| 8 | DRAW_VBO | 0 | 1 |
| 14 | SET_BLEND_COLOR | 0 | 1 |
| 22 | SET_POLYGON_STIPPLE | 0 | 1 |
| 28 | SET_SUB_CTX | 1 | 1 |
| 29 | CREATE_SUB_CTX | 1 | 1 |
| 31 | BIND_SHADER | 0 | 2 |
| | Total | 7 | 22 |

## Objects created

The table counts each object type in the CREATE_OBJECT commands.

| Number | Object type | clear.stream | triangle.stream |
| ---: | :--- | ---: | ---: |
| 1 | BLEND | 0 | 1 |
| 2 | RASTERIZER | 0 | 1 |
| 3 | DSA | 0 | 1 |
| 4 | SHADER | 2 | 2 |
| 5 | VERTEX_ELEMENTS | 0 | 1 |
| 8 | SURFACE | 1 | 1 |
| | Total | 3 | 7 |

## vtest IDs

The table counts each client message by ID. The recorder does not record ID 10.

| ID | Request | clear.stream | triangle.stream |
| ---: | :--- | ---: | ---: |
| 1 | GET_CAPS | 1 | 1 |
| 2 | RESOURCE_CREATE | 1 | 2 |
| 4 | TRANSFER_GET | 5 | 5 |
| 5 | TRANSFER_PUT | 0 | 1 |
| 6 | SUBMIT_CMD | 1 | 1 |
| 7 | RESOURCE_BUSY_WAIT | 11 | 11 |
| 8 | CREATE_RENDERER | 1 | 1 |
| 9 | GET_CAPS2 | 1 | 1 |

The GET_CAPS reply has 316 bytes in both streams. The GET_CAPS2 reply has 1392 bytes in both streams. Each reply has an 8-byte header and a body of 308 or 1384 bytes.

## Shader texts

The two shaders of `clear.stream` and the two shaders of `triangle.stream` have the same text as in the first recording. No shader text differs.

## Commands of the first recording that do not appear here

| Stream | Command |
| :--- | :--- |
| clear.stream | 38 SET_FRAMEBUFFER_STATE_NO_ATTACH |
| triangle.stream | 32 SET_TESS_STATE |
| triangle.stream | 33 SET_MIN_SAMPLES |
| triangle.stream | 38 SET_FRAMEBUFFER_STATE_NO_ATTACH |
| triangle.stream | 52 LINK_SHADER |

The decoder must accept a stream without these commands. It must also accept the first recording.

## Scene

The `scene` argument of the triangle program clears a 64 x 64 RGBA texture to black. Then it draws two quads from one vertex buffer and one index buffer. Quad A uses indexes 0 to 5, and quad B uses indexes 6 to 11. Mesa draws quad B with start 6 and an index buffer offset of 12 bytes. The vertex buffer holds 8 positions. The program prints 17 pixels after the draws.

| Step | Command | Quad | Offset uniform | Color uniform | State |
| ---: | :--- | :--- | :--- | :--- | :--- |
| 1 | DRAW_VBO | B | (-0.5, -0.5) | red | none |
| 2 | DRAW_VBO | A | (0.25, 0.25) | green | none |
| 3 | DRAW_VBO | B | (-0.75, 0) | blue | scissor (8, 40, 16, 12) |
| 4 | DRAW_VBO | A | (0.25, 0.5) | white, alpha 0.5 | scissor, SRC_ALPHA and ONE_MINUS_SRC_ALPHA |
| 5 | TRANSFER_PUT, then DRAW_VBO | B with new positions | (0, 0) | magenta | none |

Step 5 holds a `glBufferSubData` of 32 bytes at offset 32. The scissor and the blend are off in step 5.

### Commands of scene.stream

The table counts each command number of the two SUBMIT_CMD messages with `proto.Next`.

| Number | Command | Count |
| ---: | :--- | ---: |
| 1 | CREATE_OBJECT | 9 |
| 2 | BIND_OBJECT | 8 |
| 4 | SET_VIEWPORT_STATE | 1 |
| 5 | SET_FRAMEBUFFER_STATE | 1 |
| 6 | SET_VERTEX_BUFFERS | 1 |
| 7 | CLEAR | 1 |
| 8 | DRAW_VBO | 5 |
| 11 | SET_INDEX_BUFFER | 5 |
| 12 | SET_CONSTANT_BUFFER | 10 |
| 14 | SET_BLEND_COLOR | 1 |
| 15 | SET_SCISSOR_STATE | 1 |
| 22 | SET_POLYGON_STIPPLE | 1 |
| 28 | SET_SUB_CTX | 2 |
| 29 | CREATE_SUB_CTX | 1 |
| 31 | BIND_SHADER | 2 |
| | Total | 49 |

Each DRAW_VBO of the scene holds 6 vertices, mode 4 (triangles), and no instance count above 1. The index buffer is SET_INDEX_BUFFER with handle 3, size 2, and offset 0 or 12. The draw of quad B holds start 6, and the draw of quad A holds start 0.

### Objects of scene.stream

The table counts the CREATE_OBJECT commands by object type. The two RASTERIZER objects differ in the scissor bit (bit 14 of the first word). BLEND object 5 is off. BLEND object 9 enables target 0 with SRC_ALPHA (3) and ONE_MINUS_SRC_ALPHA (0x13).

| Number | Object type | Count |
| ---: | :--- | ---: |
| 1 | BLEND | 2 |
| 2 | RASTERIZER | 2 |
| 3 | DSA | 1 |
| 4 | SHADER | 2 |
| 5 | VERTEX_ELEMENTS | 1 |
| 8 | SURFACE | 1 |
| | Total | 9 |

### vtest IDs of scene.stream

The table counts the client messages by ID. The recorder does not record ID 10.

| ID | Request | Count |
| ---: | :--- | ---: |
| 1 | GET_CAPS | 1 |
| 2 | RESOURCE_CREATE | 3 |
| 4 | TRANSFER_GET | 17 |
| 5 | TRANSFER_PUT | 3 |
| 6 | SUBMIT_CMD | 2 |
| 7 | RESOURCE_BUSY_WAIT | 36 |
| 8 | CREATE_RENDERER | 1 |
| 9 | GET_CAPS2 | 1 |

The three RESOURCE_CREATE messages make resource 1, a 64 x 64 texture with format 67, resource 2, a buffer of 64 bytes with bind 16 (vertex buffer), and resource 3, a buffer of 24 bytes with bind 32 (index buffer). The three TRANSFER_PUT messages write 64 bytes to resource 2, 24 bytes to resource 3, and 32 bytes to resource 2 at offset 32.

### Pixels of scene.txt

The 17 pixels of `scene.txt` equal the 17 pixels of `scene_llvmpipe.txt`. The renderer of llvmpipe is `llvmpipe (LLVM 19.1.7, 256 bits)` with `OpenGL ES 3.2`.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 0 0 255 | Outside all quads |
| 44 44 | 255 0 0 255 | Quad B in red |
| 10 10 | 0 255 0 255 | Quad A in green |
| 20 20 | 0 255 0 255 | Quad A over quad B |
| 44 20 | 255 0 255 255 | Moved quad B in magenta |
| 12 44 | 128 128 255 191 | Blend over the scissored blue |
| 8 45 | 128 128 255 191 | Blend at the left edge of the scissor, inside |
| 7 45 | 0 0 0 255 | Left of the scissor, outside |
| 20 50 | 0 0 255 255 | Scissored blue, outside the blend |
| 23 50 | 0 0 255 255 | Right edge of the scissor, inside |
| 24 50 | 0 0 0 255 | Right edge of the scissor, outside |
| 12 52 | 0 0 0 255 | Top edge of the scissor, outside |
| 12 39 | 0 255 0 255 | Bottom edge of the scissor, outside |
| 12 40 | 128 128 255 191 | Bottom edge of the scissor, inside, blended |
| 30 44 | 255 0 0 255 | Quad B inside, outside the scissor |
| 50 10 | 255 0 255 255 | Moved quad B in magenta |
| 50 50 | 0 0 0 255 | Outside moved quad B; old positions would show magenta |

## Texture scene

The `texture` argument of the triangle program draws a 64 x 64 RGBA target in a grid of 4 x 4 cells. A cell has 16 x 16 pixels. Cell (c, r) covers the pixels 16c to 16c+15 in x and 16r to 16r+15 in y. The y of a pixel is its row in the TRANSFER_GET reply, and it equals the y of `glReadPixels`. Each cell draws one quad from its own vertex buffer with one texture and one sampler state. The program prints every fourth pixel, from (2, 2) to (62, 62).

The four textures have 4 x 4 texels and one level. Texel i is the texel at x = i mod 4 and y = i / 4.

| Texture | GL format and type | Texel i |
| :--- | :--- | :--- |
| RGBA | `GL_RGBA`, `GL_UNSIGNED_BYTE` | red 16i, green 255 - 16i, blue 64 + 8i, alpha 255 |
| Luminance | `GL_LUMINANCE`, `GL_UNSIGNED_BYTE` | 10 + 15i |
| Alpha | `GL_ALPHA`, `GL_UNSIGNED_BYTE` | 10 + 15i |
| Half float | `GL_RGBA`, `GL_HALF_FLOAT_OES` | red 0.2, green 0.4, blue 0.6 + 0.0078i, alpha 0.8 |

The TEX shader writes `texture2D(s, uv)`. The TXB shader writes `texture2D(s, uv, 4.0)`, which adds a bias of 4. A texture of 4 texels on a cell of 16 pixels has a level of detail of -2, so TEX uses the mag filter. The bias of 4 gives a level of detail of 2, so TXB uses the min filter.

| Cell | Shader | Texture | Min filter | Mag filter | Wrap S | Wrap T | Coordinates | Filter in use |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| (0, 0) | TEX | RGBA | NEAREST | NEAREST | REPEAT | REPEAT | 0 to 2 | nearest |
| (1, 0) | TEX | RGBA | LINEAR | LINEAR | CLAMP_TO_EDGE | CLAMP_TO_EDGE | -0.5 to 1.5 | linear |
| (2, 0) | TEX | RGBA | NEAREST | NEAREST | REPEAT | CLAMP_TO_EDGE | -0.5 to 1.5 | nearest |
| (3, 0) | TEX | RGBA | NEAREST | NEAREST | CLAMP_TO_EDGE | REPEAT | -0.5 to 1.5 | nearest |
| (0, 1) | TEX | Luminance | NEAREST | NEAREST | REPEAT | REPEAT | 0 to 1 | nearest |
| (1, 1) | TEX | Alpha | NEAREST | NEAREST | REPEAT | REPEAT | 0 to 1 | nearest |
| (2, 1) | TEX | Half float | NEAREST | NEAREST | REPEAT | REPEAT | 0 to 1 | nearest |
| (3, 1) | TEX | Half float | LINEAR | LINEAR | CLAMP_TO_EDGE | CLAMP_TO_EDGE | -0.5 to 1.5 | linear |
| (0, 2) | TXB | RGBA | NEAREST | LINEAR | REPEAT | REPEAT | 0 to 1 | nearest, min |
| (1, 2) | TXB | Luminance | NEAREST | LINEAR | REPEAT | REPEAT | 0 to 1 | nearest, min |
| (2, 2) | TXB | RGBA | LINEAR | NEAREST | REPEAT | REPEAT | 0 to 1 | linear, min |
| (0, 3) | TEX | RGBA | NEAREST | LINEAR | REPEAT | REPEAT | 0 to 1 | linear, mag |
| (1, 3) | TEX | RGBA | LINEAR | NEAREST | REPEAT | REPEAT | 0 to 1 | nearest, mag |

Cells (3, 2), (2, 3), and (3, 3) have no draw, so they keep the clear color 0 0 0 255. Cells (0, 2) and (0, 3) differ only in the bias. Cells (2, 2) and (1, 3) also differ only in the bias. Cells (2, 0) and (3, 0) differ only in the order of the two wraps.

### Resources of texture.stream

| Handle | Format | Size | Bind | Content |
| ---: | :--- | :--- | :--- | :--- |
| 1 | 67 R8G8B8A8_UNORM | 64 x 64 | 0xa | Target of the draws |
| 2 | 67 R8G8B8A8_UNORM | 4 x 4 | 0xa | RGBA texture |
| 3 | 134 R8G8B8X8_UNORM | 4 x 4 | 0xa | Luminance texture. Mesa writes the bytes L, L, L, 0 for each texel. |
| 4 | 67 R8G8B8A8_UNORM | 4 x 4 | 0xa | Alpha texture. Mesa writes the bytes 0, 0, 0, A for each texel. |
| 5 | 94 R16G16B16A16_FLOAT | 4 x 4 | 0x8 | Half float texture, 32 bytes in each row |
| 6 to 18 | 64, buffer | 96 bytes | 0x10 | Vertex buffer of one cell |

Resource 5 has no render target bit, because format 94 is not in the render target mask of `Caps("ggfx")`.

### Objects of texture.stream

The four sampler views have these words. The target bits of word 2 are 0 in each view. The decoder reads target 0 as the target of the resource.

| Handle | Resource | Word 2 | Word 5 | Swizzle |
| ---: | ---: | :--- | :--- | :--- |
| 7 | 2 | 0x43 | 0x688 | r, g, b, a |
| 15 | 3 | 0x86 | 0xa00 | r, r, r, ONE |
| 16 | 4 | 0x43 | 0x724 | ZERO, ZERO, ZERO, a |
| 17 | 5 | 0x5e | 0x688 | r, g, b, a |

The six sampler states differ only in S0. Each state has mip filter 2 (none), compare function 3, LOD bias 0, min LOD 0, max LOD 1000, and border 0.

| Handle | S0 | Wrap S, wrap T | Min filter, mag filter | Cells |
| ---: | :--- | :--- | :--- | :--- |
| 8 | 0x31000 | REPEAT, REPEAT | nearest, nearest | (0, 0), (0, 1), (1, 1), (2, 1) |
| 12 | 0x33212 | CLAMP_TO_EDGE, CLAMP_TO_EDGE | linear, linear | (1, 0), (3, 1) |
| 13 | 0x31010 | REPEAT, CLAMP_TO_EDGE | nearest, nearest | (2, 0) |
| 14 | 0x31002 | CLAMP_TO_EDGE, REPEAT | nearest, nearest | (3, 0) |
| 18 | 0x33000 | REPEAT, REPEAT | nearest, linear | (0, 2), (1, 2), (0, 3) |
| 19 | 0x31200 | REPEAT, REPEAT | linear, nearest | (2, 2), (1, 3) |

Each SET_SAMPLER_VIEWS and each BIND_SAMPLER_STATES of the stream has stage 1 (fragment), start slot 0, and one handle. The two fragment shaders have this text:

```text
FRAG
PROPERTY FS_COLOR0_WRITES_ALL_CBUFS 1
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
DCL TEMP[0..3]
  0: TEX OUT[0], IN[0].xyyy, SAMP[0], 2D
  1: END
```

```text
FRAG
PROPERTY FS_COLOR0_WRITES_ALL_CBUFS 1
DCL IN[0].xy, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
DCL TEMP[0]
IMM[0] UINT32 {1082130432, 0, 0, 0}
DCL TEMP[1..4]
  0: MOV TEMP[0].xyz, IN[0].xyxx
  1: MOV TEMP[0].w, IMM[0].xxxx
  2: TXB OUT[0], TEMP[0], SAMP[0], 2D
  3: END
```

The two vertex shaders have the same text. They copy IN[0] to the position and IN[1] to GENERIC[0].

### Counts of texture.stream

| Number | Command | Count |
| ---: | :--- | ---: |
| 1 | CREATE_OBJECT | 19 |
| 2 | BIND_OBJECT | 4 |
| 4 | SET_VIEWPORT_STATE | 1 |
| 5 | SET_FRAMEBUFFER_STATE | 1 |
| 6 | SET_VERTEX_BUFFERS | 13 |
| 7 | CLEAR | 1 |
| 8 | DRAW_VBO | 13 |
| 10 | SET_SAMPLER_VIEWS | 13 |
| 14 | SET_BLEND_COLOR | 1 |
| 18 | BIND_SAMPLER_STATES | 13 |
| 22 | SET_POLYGON_STIPPLE | 1 |
| 28 | SET_SUB_CTX | 1 |
| 29 | CREATE_SUB_CTX | 1 |
| 31 | BIND_SHADER | 6 |
| | Total | 88 |

| Number | Object type | Count |
| ---: | :--- | ---: |
| 1 | BLEND | 1 |
| 2 | RASTERIZER | 1 |
| 3 | DSA | 1 |
| 4 | SHADER | 4 |
| 5 | VERTEX_ELEMENTS | 1 |
| 6 | SAMPLER_VIEW | 4 |
| 7 | SAMPLER_STATE | 6 |
| 8 | SURFACE | 1 |
| | Total | 19 |

| ID | Request | Count |
| ---: | :--- | ---: |
| 1 | GET_CAPS | 1 |
| 2 | RESOURCE_CREATE | 18 |
| 4 | TRANSFER_GET | 1 |
| 5 | TRANSFER_PUT | 17 |
| 6 | SUBMIT_CMD | 1 |
| 7 | RESOURCE_BUSY_WAIT | 7 |
| 8 | CREATE_RENDERER | 1 |
| 9 | GET_CAPS2 | 1 |

The TRANSFER_PUT messages write the texels of resources 2 to 5 and the vertices of resources 6 to 18. The TRANSFER_GET message reads the 16384 bytes of resource 1.

### Pixels of texture.txt

The 256 pixels of `texture.txt` equal the 256 pixels of `texture_llvmpipe.txt`. `TestTextureStream` compares all 4096 pixels of the TRANSFER_GET reply with the recorded reply. Each pixel of a nearest cell or an empty cell must be equal. In the linear cells (1, 0), (3, 1), (2, 2), and (0, 3), each channel may differ by 2/255.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 80 175 104 255 | RGBA texel 5, nearest |
| 2 18 | 10 10 10 255 | Luminance view with the swizzle r, r, r, ONE |
| 18 18 | 0 0 0 10 | Alpha view with the swizzle ZERO, ZERO, ZERO, a |
| 34 18 | 51 102 153 204 | Half float texel 0 |
| 2 34 | 0 255 64 255 | TXB with a bias, nearest min filter |
| 2 50 | 10 245 69 255 | TEX without a bias, linear mag filter |

## Probe

The probe program `record/probe.c` records the words of sampler views, sampler states, SET_SAMPLER_VIEWS, and BIND_SAMPLER_STATES. Each step changes one GL value from step 0 and draws one quad. A CLEAR with the red value step/256 starts each step. `probeSteps` in `virgl/sampler_test.go` splits the stream at these clears. The commands before the first CLEAR belong to step -1.

The probe needs texture views, view swizzles, texture arrays, depth compare, and texture reads in a vertex shader. OpenGL ES 2.0 of `Caps("ggfx")` has none of them. So the probe uses desktop OpenGL and the capabilities of `virgl_test_server`. Its renderer is `virgl (LLVMPIPE (LLVM 19.1.7, 256 bits))` with `4.3 (Compatibility Profile)`. `TestLimitedRecordings` does not count `probe.stream`, because its capability replies are not those of `Caps("ggfx")`.

| Step | GL change from step 0 | Step | GL change from step 0 |
| ---: | :--- | ---: | :--- |
| 0 | Base | 19 | Swizzle r ONE |
| 1 | Wrap S CLAMP_TO_EDGE | 20 | Base level 1 |
| 2 | Wrap T CLAMP_TO_EDGE | 21 | Max level 1 |
| 3 | Wrap R CLAMP_TO_EDGE | 22 | Another RGBA texture |
| 4 | Wrap S MIRRORED_REPEAT | 23 | `GL_RGBA16F` texture |
| 5 | Wrap S CLAMP_TO_BORDER | 24 | View of the base texture with the format `GL_SRGB8_ALPHA8` |
| 6 | Mag filter LINEAR | 25 | View of the base texture with the target 2D array |
| 7 | Min filter LINEAR | 26 | 2D array texture of 4 layers |
| 8 | Min filter NEAREST_MIPMAP_NEAREST | 27 | View of layers 1 and 2 |
| 9 | Min filter NEAREST_MIPMAP_LINEAR | 28 | Depth texture without compare |
| 10 | LOD bias 1.5 | 29 | Depth texture, compare LEQUAL |
| 11 | Min LOD 0.5 | 30 | Depth texture, compare GREATER |
| 12 | Max LOD 2.5 | 31 | Texture in the vertex stage |
| 13 | Wrap S CLAMP_TO_BORDER with a border color | 32 | Texture unit 1 |
| 14 | Swizzle r green | 33 | Texture units 0 and 1 |
| 15 | Swizzle g blue | 34 | Unit 0 after units 0 and 1 |
| 16 | Swizzle b alpha | 35 | Vertex stage without a level |
| 17 | Swizzle a red | 36 | `GL_R8` texture |
| 18 | Swizzle r ZERO | | |

| Handle | Target | Format | Size | Last level | Use |
| ---: | ---: | :--- | :--- | ---: | :--- |
| 1 | 2 | 67 | 64 x 64 | 0 | Target of the draws |
| 2 | 0 | 64 | 48 bytes | 0 | Vertex buffer |
| 3 | 2 | 67 | 4 x 4 | 2 | Base texture |
| 4 | 2 | 67 | 4 x 4 | 2 | Texture of step 22 |
| 5 | 2 | 94 | 4 x 4 | 2 | `GL_RGBA16F` texture of step 23 |
| 6 | 7 | 67 | 4 x 4, 4 layers | 0 | 2D array texture of steps 26 and 27 |
| 7 | 2 | 21 | 4 x 4 | 0 | `GL_DEPTH_COMPONENT24` texture of steps 28 to 30 |
| 8 | 2 | 64 | 4 x 4 | 0 | `GL_R8` texture of step 36 |

### Field positions

Each field below has a step that changes only that field, or two steps that differ only in it. A step with a new texture, such as step 23, 26, 28, or 36, also changes the resource. `TestSamplerFieldPositions` decodes the object of each step and compares it with step 0 plus the changes of that step. The width of a field ends at the start of the next field.

The sampler state (object 7) has the words [handle, S0, LOD bias, min LOD, max LOD, border red, border green, border blue, border alpha]. Step 0 has S0 0x31000, LOD bias 0, min LOD 0, max LOD 1000, and border 0.

| Field | Word and bits | Proof in probe.stream |
| :--- | :--- | :--- |
| Wrap S | S0 bits 0 to 2 | Step 0 has 0 (REPEAT). Step 1 has 0x31002 (2, CLAMP_TO_EDGE). Step 4 has 0x31004 (4, MIRRORED_REPEAT). Step 5 has 0x31003 (3, CLAMP_TO_BORDER). |
| Wrap T | S0 bits 3 to 5 | Step 2 has 0x31010 (2). |
| Wrap R | S0 bits 6 to 8 | Step 3 has 0x31080 (2). |
| Min filter | S0 bits 9 to 10 | Step 7 has 0x31200 (1, linear). |
| Mip filter | S0 bits 11 to 12 | Step 0 has 2 (none). Step 8 has 0x30000 (0, nearest). Step 9 has 0x30800 (1, linear). |
| Mag filter | S0 bits 13 to 14 | Step 6 has 0x33000 (1, linear). |
| Compare mode | S0 bit 15 | Step 29 has 0x39000 (1). |
| Compare function | S0 bits 16 to 18 | Step 0 has 3. Step 30 has 0x49000 (4). |
| LOD bias | Word 2, float | Step 10 has 0x3fc00000 (1.5). |
| Min LOD | Word 3, float | Step 11 has 0x3f000000 (0.5). |
| Max LOD | Word 4, float | Step 12 has 0x40200000 (2.5). |
| Border color | Words 5 to 8, float | Step 13 has 0.25, 0.5, 0.75, and 1 with S0 0x31003. |

The sampler view (object 6) has the words [handle, resource, format and target, layers, levels, swizzle]. Step 0 has [0xf 0x3 0x2000043 0x0 0x200 0x688].

| Field | Word and bits | Proof in probe.stream |
| :--- | :--- | :--- |
| Resource | Word 1 | Step 22 has 4 in place of 3. |
| Format | Word 2 bits 0 to 23 | Step 24 has 0x68 (104) on resource 3. Step 23 has 0x5e (94). Step 28 has 0x15 (21). Step 36 has 0x40 (64). |
| Target | Word 2 bits 24 to 31 | Step 0 has 2 (2D). Step 25 has 7 (2D array). `texture.stream` has 0 in each view. |
| First layer | Word 3 bits 0 to 15 | Step 27 has 0x20001 (first 1). |
| Last layer | Word 3 bits 16 to 31 | Step 26 has 0x30000 (last 3). Step 27 has 0x20001 (last 2). |
| First level | Word 4 bits 0 to 7 | Step 20 has 0x201 (first 1). |
| Last level | Word 4 bits 8 to 15 | Step 0 has 0x200 (last 2). Step 21 has 0x100 (last 1). Step 36 has 0 (last 0). |
| Swizzle r | Word 5 bits 0 to 2 | Step 14 has 0x689 (1). Step 18 has 0x68c (4, ZERO). Step 19 has 0x68d (5, ONE). |
| Swizzle g | Word 5 bits 3 to 5 | Step 15 has 0x690 (2). |
| Swizzle b | Word 5 bits 6 to 8 | Step 16 has 0x6c8 (3). |
| Swizzle a | Word 5 bits 9 to 11 | Step 17 has 0x088 (0). |

SET_SAMPLER_VIEWS (command 10) and BIND_SAMPLER_STATES (command 18) have the words [stage, start slot, handle, ...]. Steps 0 to 30 send [0x1 0x0 handle] for both commands.

| Command | Field | Word | Proof in probe.stream |
| :--- | :--- | :--- | :--- |
| SET_SAMPLER_VIEWS | Stage | 0 | Step 31 has [0x0 0x0 0x32] for the vertex stage. The fragment stage has 1. |
| SET_SAMPLER_VIEWS | Start slot | 1 | Step 34 has [0x1 0x1 0x29] after [0x1 0x0 0x29]. |
| SET_SAMPLER_VIEWS | Handles | 2 and up | Step 33 has [0x1 0x0 0x29 0x32] for two units. |
| BIND_SAMPLER_STATES | Stage | 0 | Step 31 has [0x0 0x0 0x10]. |
| BIND_SAMPLER_STATES | Start slot | 1 | Word 1 is 0 in every command of both streams. |
| BIND_SAMPLER_STATES | Handles | 2 and up | Step 33 has [0x1 0x0 0x10 0x10] for two units. |

| Format | Number | Proof |
| :--- | ---: | :--- |
| R16G16B16A16_FLOAT | 94 | RES_CREATE of resource 5 (`GL_RGBA16F`) has format 94. The view of step 23 has word 2 0x200005e. Resource 5 of `texture.stream` also has format 94. |
| R8_UNORM | 64 | RES_CREATE of resource 8 (`GL_R8`) has format 64. The view of step 36 is [0x33 0x8 0x2000040 0x0 0x0 0xb20]. |

The decoder ignores S0 bits 19 to 31 and word 4 bits 16 to 31, because no step sets them. BIND_SAMPLER_STATES accepts only start slot 0, because no recording has another value. A draw refuses a depth texture, so the compare mode and the compare function have no effect.
