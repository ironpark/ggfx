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
| `arith.stream` | Stream of a run that draws the arithmetic scene of section "Arithmetic scene" below. |
| `arith.txt` | Output of the arithmetic scene over the recorder. |
| `arith_llvmpipe.txt` | Output of the arithmetic scene on llvmpipe in the same guest. |
| `integer.stream` | Stream of a run that draws the integer scene of section "Integer scene" below. |
| `integer.txt` | Output of the integer scene over the recorder. |
| `integer_llvmpipe.txt` | Output of the integer scene on llvmpipe in the same guest. |
| `kill.stream` | Stream of a run that draws the kill scene of section "Kill scene" below, into a framebuffer object and into a pbuffer. |
| `kill.txt` | Output of the kill scene over the recorder. |
| `kill_llvmpipe.txt` | Output of the kill scene on llvmpipe in the same guest. |
| `branch.stream` | Stream of a run that draws the branch scene of section "Branch scene" below. |
| `branch.txt` | Output of the branch scene over the recorder. |
| `branch_llvmpipe.txt` | Output of the branch scene on llvmpipe in the same guest. |
| `loop.stream` | Stream of a run that draws the loop scene of section "Loop scene" below. |
| `loop.txt` | Output of the loop scene over the recorder. |
| `loop_llvmpipe.txt` | Output of the loop scene on llvmpipe in the same guest. |
| `deriv.stream` | Stream of a run that draws the derivative scene of section "Derivative scene" below, into a framebuffer object and into a pbuffer. |
| `deriv.txt` | Output of the derivative scene over the recorder. |
| `deriv_llvmpipe.txt` | Output of the derivative scene on llvmpipe in the same guest. |
| `configs.txt` | Output of the `configs` argument: the EGL configs of `Caps("ggfx")`, the names of `GL_EXTENSIONS`, and the limits that Mesa reports. The run draws nothing, so it keeps no stream. |
| `stencil.stream` | Stream of a run that draws the `stencil` scene of section "Stencil scene" below, into a framebuffer object and into a pbuffer. |
| `stencil.txt` | Output of the `stencil` scene over the recorder. |
| `stencil_llvmpipe.txt` | Output of the `stencil` scene on llvmpipe in the same guest. |
| `depth.stream` | Stream of a run that draws the `depth` scene of section "Depth scene" below, into a framebuffer object and into a pbuffer. |
| `depth.txt` | Output of the `depth` scene over the recorder. |
| `depth_llvmpipe.txt` | Output of the `depth` scene on llvmpipe in the same guest. |
| `dsclear.stream` | Stream of a run that draws the `dsclear` scene of section "Clear scene" below, into a framebuffer object and into a pbuffer. |
| `dsclear.txt` | Output of the `dsclear` scene over the recorder. |
| `dsclear_llvmpipe.txt` | Output of the `dsclear` scene on llvmpipe in the same guest. |
| `dsafields.stream` | Stream of a run that draws the `dsafields` scene of section "Field scene" below, into a framebuffer object and into a pbuffer. |
| `dsafields.txt` | Output of the `dsafields` scene over the recorder. |
| `dsafields_llvmpipe.txt` | Output of the `dsafields` scene on llvmpipe in the same guest. |
| `stencilref.stream` | Stream of a run that draws the `stencilref` scene of section "Reference scenes" below, into a framebuffer object and into a pbuffer. |
| `stencilref.txt` | Output of the `stencilref` scene over the recorder. |
| `stencilref_llvmpipe.txt` | Output of the `stencilref` scene on llvmpipe in the same guest. |
| `stencilref2.stream` | Stream of a run that draws the `stencilref2` scene of section "Reference scenes" below, into a framebuffer object only. |
| `stencilref2.txt` | Output of the `stencilref2` scene over the recorder. |
| `stencilref2_llvmpipe.txt` | Output of the `stencilref2` scene on llvmpipe in the same guest. |
| `depthtex.stream` | Stream of a run that draws the `depthtex` scene of section "Depth texture scene" below, into a framebuffer object and into a pbuffer. |
| `depthtex.txt` | Output of the `depthtex` scene over the recorder. |
| `depthtex_llvmpipe.txt` | Output of the `depthtex` scene on llvmpipe in the same guest. |
| `offset.stream` | Stream of a run that draws the `offset` scene of section "Offset scenes" below, into a framebuffer object and into a pbuffer. |
| `offset.txt` | Output of the `offset` scene over the recorder. |
| `offset_llvmpipe.txt` | Output of the `offset` scene on llvmpipe in the same guest. |
| `offset2.stream` | Stream of a run that draws the `offset2` scene of section "Offset scenes" below, into a framebuffer object only. |
| `offset2.txt` | Output of the `offset2` scene over the recorder. |
| `offset2_llvmpipe.txt` | Output of the `offset2` scene on llvmpipe in the same guest. |
| `copysub.stream` | Stream of a run that draws the `copysub` scene of section "Copy scenes" below. |
| `copysub.txt` | Output of the `copysub` scene over the recorder. |
| `copysub_llvmpipe.txt` | Output of the `copysub` scene on llvmpipe in the same guest. |
| `copyimg.stream` | Stream of a run that draws the `copyimg` scene of section "Copy scenes" below. |
| `copyimg.txt` | Output of the `copyimg` scene over the recorder. |
| `copyimg_llvmpipe.txt` | Output of the `copyimg` scene on llvmpipe in the same guest. |
| `copyrgb.stream` | Stream of a run that draws the `copyrgb` scene of section "Copy scenes" below. |
| `copyrgb.txt` | Output of the `copyrgb` scene over the recorder. The line `rgb` starts the pixels of the RGB texture. |
| `copyrgb_llvmpipe.txt` | Output of the `copyrgb` scene on llvmpipe in the same guest. |
| `copypb.stream` | Stream of a run that draws the `copypb` scene of section "Copy scenes" below. |
| `copypb.txt` | Output of the `copypb` scene over the recorder. |
| `copypb_llvmpipe.txt` | Output of the `copypb` scene on llvmpipe in the same guest. |
| `mipmap.stream` | Stream of a run that draws the `mipmap` scene of section "Copy scenes" below. The decoder refuses it. |
| `mipmap.txt` | Output of the `mipmap` scene over the recorder. |
| `mipmap_llvmpipe.txt` | Output of the `mipmap` scene on llvmpipe in the same guest. |
| `vformats.stream` | Stream of a run that draws the `vformats` scene of section "Vertex scenes" below. The decoder refuses it. |
| `vformats.txt` | Output of the `vformats` scene over the recorder. It names the GL form of each cell. |
| `vformats_llvmpipe.txt` | Output of the `vformats` scene on llvmpipe in the same guest. |
| `constattr.stream` | Stream of a run that draws the `constattr` scene of section "Vertex scenes" below. |
| `constattr.txt` | Output of the `constattr` scene over the recorder. |
| `constattr_llvmpipe.txt` | Output of the `constattr` scene on llvmpipe in the same guest. |
| `ushort2.stream` | Stream of a run that draws the `ushort2` scene of section "Vertex scenes" below. |
| `ushort2.txt` | Output of the `ushort2` scene over the recorder. |
| `ushort2_llvmpipe.txt` | Output of the `ushort2` scene on llvmpipe in the same guest. |
| `instanced.stream` | Stream of a run that draws the `instanced` scene of section "Vertex scenes" below. |
| `instanced.txt` | Output of the `instanced` scene over the recorder. |
| `instanced_llvmpipe.txt` | Output of the `instanced` scene on llvmpipe in the same guest. |
| `lines.stream` | Stream of a run that draws the `lines` scene of section "Vertex scenes" below. |
| `lines.txt` | Output of the `lines` scene over the recorder. |
| `lines_llvmpipe.txt` | Output of the `lines` scene on llvmpipe in the same guest. |
| `pointcoord.stream` | Stream of a run that draws the `pointcoord` scene of section "Vertex scenes" below. The decoder refuses it. |
| `pointcoord.txt` | Output of the `pointcoord` scene over the recorder. |
| `pointcoord_llvmpipe.txt` | Output of the `pointcoord` scene on llvmpipe in the same guest. |
| `probe.stream` | Stream of the probe program `record/probe.c`, recorded with the capabilities of `virgl_test_server`. |
| `probe.txt` | Output of the probe over the recorder. It names each step. |

`TestCapsFile` compares `caps_v2.bin` with the code. `TestLimitedRecordings` counts the commands, the objects, and the messages of `clear.stream`, `triangle.stream`, `scene.stream`, `texture.stream`, `arith.stream`, `integer.stream`, `kill.stream`, `branch.stream`, `loop.stream`, and `deriv.stream`. It counts the same values for the streams of section "Depth and stencil scenes". It also compares their capability replies with the code. `TestDrawScene` replays `scene.stream` on each device, and `TestTextureStream` replays `texture.stream`. `TestArithStream`, `TestIntegerStream`, `TestKillStream`, `TestBranchStream`, `TestLoopStream`, and `TestDerivStream` replay the streams of section "Opcode scenes". `TestSamplerFieldPositions` decodes the objects of `probe.stream` and finds the fields of section "Field positions". `TestDepthStencilStreams`, `TestStencilRef2Refused`, and `TestOffset2Refused` replay the streams of section "Depth and stencil scenes". `TestDSAFieldPositions` decodes the DSA objects of `dsafields.stream`, and `TestRasterizerOffsetFields` decodes the RASTERIZER objects of `offset.stream`. `TestCapsMasksAccepted` gives each format of each mask of `Caps("ggfx")` to the decoder for the use of that mask. `TestBlitStreams` and `TestMipmapRefused` replay the streams of section "Copy scenes", and `TestBlitRecordedWords` and `TestBlitMipmapRefused` decode their BLIT commands. `TestConstattrStream`, `TestUshort2Stream`, `TestInstancedStream`, and `TestVformatsStreamRefused` replay the streams of section "Vertex scenes". `TestVertexFormatsRecorded` and `TestVertexScenesRecorded` decode their vertex elements and draws. `TestDrawRefusedElementsKeepLayout` and `TestDrawElementOffset53` send commands that the recordings do not hold.

## Command

```text
CAPS=<path of caps_v2.bin> RUNGV=<path to rungv> GVX_CACHE_DIR=<layer cache directory> bash virgl/testdata/record/run.sh <destination directory>
```

The script replaces the body of the reply to GET_CAPS2 with `caps_v2.bin`. It replaces the body of the reply to GET_CAPS with the first 308 bytes of the same file. The probe run is an exception: the recorder sends the replies of `virgl_test_server` to it. Copy `clear.stream`, `triangle.stream`, `triangle.txt`, `scene.stream`, `scene.txt`, and `scene_llvmpipe.txt` from the destination directory into this directory. Also copy `texture.stream`, `texture.txt`, `texture_llvmpipe.txt`, `probe.stream`, and `probe.txt`. Also copy the `.stream` file, the `.txt` file, and the `_llvmpipe.txt` file of `arith`, `integer`, `kill`, `branch`, `loop`, and `deriv`. Also copy `configs.txt`. Also copy the `.stream`, `.txt`, and `_llvmpipe.txt` files of each scene of sections "Depth and stencil scenes", "Copy scenes", and "Vertex scenes". Do not copy `llvmpipe.txt`. A change of `Caps("ggfx")` changes the capability replies, so record each stream again after it.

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

The three RESOURCE_CREATE messages make three resources. Resource 1 is a 64 x 64 texture with format 67. Resource 2 is a buffer of 64 bytes with bind 16 (vertex buffer). Resource 3 is a buffer of 24 bytes with bind 32 (index buffer). The three TRANSFER_PUT messages write 64 bytes to resource 2, 24 bytes to resource 3, and 32 bytes to resource 2 at offset 32.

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

## Opcode scenes

The arguments `arith`, `integer`, `kill`, `branch`, `loop`, and `deriv` of the triangle program draw the scenes of this section. Mesa writes the opcodes of section "Opcodes" for them. The arithmetic, integer, branch, and loop scenes use the grid of 4 x 4 cells of section "Texture scene". Each cell draws one quad with the coordinates `uv` from 0 to 1, unless a section gives other coordinates. The program prints every fourth pixel, from (2, 2) to (62, 62). The pixels of each `.txt` file equal the pixels of its `_llvmpipe.txt` file, with one exception in section "Loop scene".

`TestArithStream`, `TestIntegerStream`, `TestKillStream`, `TestBranchStream`, `TestLoopStream`, and `TestDerivStream` compare all 4096 pixels of each TRANSFER_GET reply with the recorded reply. They run on WARP and on the hardware device. Each pixel must be equal, with one exception. In row 2 of the arithmetic scene, each channel may differ by 2/255, because the devices round POW, EX2, and DIV in different ways. The branch, loop, and derivative scenes have the tolerance 0 on both devices.

### Arithmetic scene

Row 0 draws the compares, row 1 draws `sign`, and row 2 draws `pow`, `exp2`, and a division. Row 3 has no draw, so it keeps the clear color 0 0 0 255. Each cell has its own uniform `k`. The fragment shader of each row writes this color:

```text
row 0: vec4(uv.x < k.x ? 1.0 : 0.2, uv.y >= k.y ? 0.8 : 0.0, floor(uv.x * 4.0) == k.z ? 0.6 : 0.4, floor(uv.y * 4.0) != k.w ? 1.0 : 0.2)
row 1: sign(vec4(uv.x - k.x, k.y - uv.y, k.z, k.w)) * 0.4 + 0.6
row 2: vec4(pow(uv.x, k.x), exp2(uv.y * k.y) * 0.125, k.z / (uv.x + k.w), 1.0)
```

| Row | k of cell 0 | k of cell 1 | k of cell 2 | k of cell 3 |
| ---: | :--- | :--- | :--- | :--- |
| 0 | (0.5, 0.5, 2, 1) | (0.25, 0.75, 0, 3) | (0.75, 0.25, 3, 0) | (1.5, -0.5, 5, 2) |
| 1 | (0.5, 0.5, 0, 1) | (0.25, 0.75, -2, 0) | (0.75, 0.25, 3, -1) | (2, -1, 0, 0) |
| 2 | (2, 3, 0.25, 0.25) | (0.5, 1, 0.5, 1) | (3, 2, 0.125, 0.125) | (1, 0, 1, 1) |

Mesa writes each conditional expression of row 0 as a float compare and UCMP. The vertex shader of row 1 computes `uv.x - k.x` and `k.y - uv.y`, so the fragment shader of row 1 reads them from IN[0].

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 255 0 102 255 | Compares of cell (0, 0): red 1.0, green 0.0, blue 0.4, alpha 1.0 |
| 34 2 | 255 0 102 51 | Cell (2, 0): `floor(uv.y * 4.0)` is 0 and equals `k.w`, so alpha is 0.2 |
| 2 18 | 51 255 153 255 | Sign of cell (0, 1): -1, 1, 0, and 1 |
| 2 34 | 6 44 157 255 | Cell (0, 2): pow(0.15625, 2), exp2(0.46875) / 8, and 0.25 / 0.40625 |
| 2 50 | 0 0 0 255 | Row 3, no draw |

### Integer scene

The `integer` argument draws two programs with the uniform `int n`. Each program draws six cells. Cell i of a program has n = i - 3 and lies at (i mod 4, r + i / 4). The first program has r = 0, and the second program has r = 2. Cells (2, 1), (3, 1), (2, 3), and (3, 3) have no draw. The fragment shaders write these colors:

```text
rows 0 and 1: vec4(float(j) * 0.0625, lo || hi ? 0.8 : 0.2, mid ? 1.0 : 0.4, 1.0)
              with j = n + 3, lo = j < 2, hi = j >= 4, and mid = j < 5 && n >= -2
rows 2 and 3: arr[n + 3] with uniform vec4 arr[6]
```

Element i of `arr` holds the bytes 20 + 30i, 200 - 30i, 10i, and 50 + 40i, divided by 255. The second program reads n from CONST[0].x and `arr` from CONST[1..6]. Mesa computes the index (64 + (n << 4)) >> 4, which is n + 4, with SHL, UADD, and USHR. Then UARL writes the index to ADDR[0].x.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 204 102 255 | n = -3: j is 0, lo is true, mid is false |
| 18 2 | 16 204 255 255 | n = -2: j is 1, lo is true, mid is true |
| 34 2 | 32 51 255 255 | n = -1: j is 2, lo and hi are false |
| 18 18 | 80 204 102 255 | n = 2: j is 5, hi is true, mid is false |
| 34 18 | 0 0 0 255 | No draw |
| 2 34 | 20 200 0 50 | n = -3 reads `arr[0]` |
| 18 50 | 170 50 50 250 | n = 2 reads `arr[5]` |

### Kill scene

The `kill` argument draws one quad over the whole target. The fragment shader discards a pixel when `gl_FragCoord.x < 20.5` or `gl_FragCoord.y >= 40.5`. Each other pixel has the color `vec4(gl_FragCoord.x / 64.0, gl_FragCoord.y / 64.0, 0.25, 1.0)`. The program draws the scene into a framebuffer object first. Then it draws the scene into a 64 x 64 pbuffer surface of EGL. For each draw, it prints every fourth pixel and 8 pixels at the edges of the discard. The line `pbuffer` starts the second list.

Mesa sends the same shader for the two draws. It declares `PROPERTY FS_COORD_ORIGIN LOWER_LEFT`, `PROPERTY FS_COORD_PIXEL_CENTER HALF_INTEGER`, and `DCL IN[0], POSITION, LINEAR`. The shader computes the y of `gl_FragCoord` as IN[0].y * CONST[1].x + CONST[1].y. The two draws differ in the viewport and in CONST[1].

| Draw | Surface resource | Format | Viewport scale y | CONST[1] | y of `gl_FragCoord` | Black rows of the reply at x = 30 |
| :--- | ---: | :--- | ---: | :--- | :--- | :--- |
| Framebuffer object | 1 | 67 R8G8B8A8_UNORM | 32 | (1, 0, -1, 64) | IN[0].y | 40 to 63 |
| Pbuffer | 3 | 2 B8G8R8X8_UNORM | -32 | (-1, 64, 1, 0) | 64 - IN[0].y | 0 to 23 |

Both replies fit the shader only when IN[0].y is the row of the resource plus 0.5. This holds for both signs of the viewport scale y. So the decoder reads IN POSITION as it is with FS_COORD_ORIGIN LOWER_LEFT (1). No recording reads IN POSITION with UPPER_LEFT (0), so the decoder refuses a shader that reads IN POSITION without LOWER_LEFT. It accepts only FS_COORD_PIXEL_CENTER HALF_INTEGER (0). `TestShaderLowerLeft` draws a triangle over half of the target with both signs and verifies the rows and the positions. The pbuffer reply holds the bytes B, G, R, and X. Its row 24 at x = 30 is 64 157 122 255.

The 264 pixels of the two lists are equal. The y of a pixel in `kill.txt` is the y of `glReadPixels`.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 19 10 | 0 0 0 255 | x is 19.5, below 20.5, so KILL_IF discards the pixel |
| 20 10 | 82 42 64 255 | x is 20.5: red 20.5/64, green 10.5/64 |
| 30 39 | 122 157 64 255 | y is 39.5 |
| 30 40 | 0 0 0 255 | y is 40.5, so KILL_IF discards the pixel |
| 63 0 | 253 2 64 255 | Last pixel of row 0 |

### Branch scene

The `branch` argument clears the target to 0 0 0 255 and draws three programs with `if` and `else`. Each cell has its own uniform `k` and samples the RGBA texture of section "Texture scene". The filters are NEAREST with REPEAT, with one exception: cell (1, 0) has the min filter LINEAR and the mag filter NEAREST. The fragment shaders write these colors:

```text
row 0: k.x > 0.5 ? texture2D(s, uv * k.y, k.z) : vec4(uv.x, uv.y, k.w, 1.0)
row 1: uv.x < k.x ? texture2D(s, uv) : (uv.y > k.y ? discard : vec4(uv.y, k.z, uv.x, 1.0))
row 2: uv.x < k.x ? (uv.y < k.y ? texture2D(s, uv) : texture2D(s, uv.yx).bgra) : vec4(k.z, uv.y, uv.x, 1.0)
```

| Row | k of cell 0 | k of cell 1 | k of cell 2 | k of cell 3 |
| ---: | :--- | :--- | :--- | :--- |
| 0 | (1, 1, 0, 0) | (1, 1, 4, 0) | (0, 1, 0, 0.25) | (1, 2, 0, 0) |
| 1 | (0.5, 0.75, 0.25, 0) | (0.25, 0.5, 0.75, 0) | (1.5, 0.5, 0.5, 0) | (-1, 2, 0.25, 0) |
| 2 | (0.5, 0.5, 0.25, 0) | (0.75, 0.25, 0.75, 0) | no draw | no draw |

Row 0 has a uniform condition, and row 1 has a varying condition. Mesa writes UIF, ELSE, and ENDIF for each `if`. The sample of row 0 is TXB. A texture of 4 x 4 texels on a cell of 16 pixels has a level of detail of -2. The bias of 4 of cell (1, 0) gives a level of detail of 2. So the sample uses the min filter inside the branch. Row 2 nests a UIF inside a UIF.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 255 64 255 | Row 0, texel 0, nearest |
| 18 2 | 10 245 69 255 | Cell (1, 0): the linear min filter inside a branch |
| 34 2 | 40 40 64 255 | Cell (2, 0): the ELSE block |
| 10 18 | 40 64 167 255 | Cell (0, 1): the ELSE block with a varying condition |
| 10 30 | 0 0 0 255 | Cell (0, 1): KILL_IF inside the ELSE block discards the pixel |
| 2 46 | 88 207 48 255 | Cell (0, 2): the inner ELSE block, `texture2D(s, uv.yx).bgra` |
| 14 46 | 64 231 231 255 | Cell (0, 2): the outer ELSE block |

### Loop scene

The `loop` argument clears the target to 0 0 0 255 and draws three programs with `for` and `break`. The fragment shaders run these loops:

```text
row 0: for (i = 0; i < 64; i++) { if (i >= n) break; for (j = 0; j < 64; j++) { if (j >= m) break; acc += k; } }
row 1: for (i = 0; i < 64; i++) { if (x > uv.x) break; acc += texture2D(s, vec2(x + 0.125, uv.y)) * 0.2; x += 0.25; }
row 2: for (i = 0; i < 64; i++) { if (i >= n) break; a += 0.0625; if (uv.x < a * k.x) discard; }
```

Row 0 writes `acc` with k = (0.0078125, 0.01171875, 0.00390625, 0.03125). Its cells have (n, m) = (0, 5), (1, 1), (3, 2), and (100, 3). The bound 64 ends the outer loop of cell (3, 0). Row 1 has two cells. Cell (0, 1) has `uv` from 0 to 1, and cell (1, 1) has `uv` from -0.5 to 1.5. The number of iterations of row 1 differs between pixels, and each iteration samples the RGBA texture with NEAREST filters. Row 2 writes `vec4(a, uv.x, uv.y, 1.0)` with k.x = 2, and its cells have n = 2 and n = 5. Mesa writes the bound 64 of `i < 64` as IMIN of n and 64.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 0 0 0 | n = 0: no iteration |
| 34 2 | 12 18 6 48 | 6 iterations of k |
| 50 2 | 255 255 191 255 | 64 * 3 iterations of k, clamped |
| 14 18 | 19 185 61 204 | Four samples inside the loop |
| 18 18 | 0 0 0 0 | uv.x below 0: BRK before the first sample |
| 2 34 | 0 0 0 255 | KILL_IF inside the loop discards the pixel |
| 26 34 | 80 167 40 255 | n = 5: five iterations, no discard |

Three pixels of row 1 differ by 1 in green between `loop.txt` and `loop_llvmpipe.txt`: (14, 22), (26, 22), and (26, 30). The reply holds the value of `loop.txt`, and the replay on both devices gives the same value.

### Derivative scene

The `deriv` argument draws one program with `dFdx` and `dFdy` of the extension `GL_OES_standard_derivatives`. The left half of the target and the right half each have `uv` from 0 to 1. So `uv.x` grows by 1/32 for each pixel, and `uv.y` grows by 1/64 for each row. The fragment shader writes this color:

```text
p = vec2(uv.x + 2.0 * uv.y, 3.0 * uv.x - uv.y)
c = vec4(0.5 + dFdx(p.x) * k.x, 0.5 + dFdy(p.x) * k.x, 0.25, 1.0)
if (k.y > 0.5) { t = texture2D(s, uv); q = p.y * t.a; c.z = 0.5 + (dFdx(q) * 0.5 + dFdy(q)) * k.x; }
```

The left half has k = (2, 1, 0, 0), and the right half has k = (2, 0, 0, 0). The texture is the RGBA texture with alpha 1, so q equals p.y. The sample keeps the UIF: without it, Mesa writes the branch as UCMP. The program draws the scene into a framebuffer object first. Then it draws the scene into a 64 x 64 pbuffer surface, as the kill scene does. The color keeps alpha 1, because the pbuffer has no alpha channel.

| Draw | Viewport scale y | CONST[1] | Pixel 2 2 | Pixel 34 2 |
| :--- | ---: | :--- | :--- | :--- |
| Framebuffer object | 32 | (1, 0, -1, 64) | 143 143 143 255 | 143 143 64 255 |
| Pbuffer | -32 | (-1, 64, 1, 0) | 143 143 143 255 | 143 143 64 255 |

Each pixel of each half has the same value. Red is 0.5 + 2/32, and green is 0.5 + 2 * 2/64. Blue of the left half is 0.5 + 2 * (3/32 * 0.5 - 1/64). Mesa multiplies the operand of each DDY by CONST[1].x, as in `6: MUL TEMP[9].x, TEMP[3].xxxx, CONST[1].xxxx` and `7: DDY TEMP[10].x, TEMP[9].xxxx`. Section "DDY" gives the rule that follows from these values.

### Counts of the opcode streams

The tables count the commands, the objects, and the client messages of the three streams. The recorder does not record ID 10.

| Number | Command | arith.stream | integer.stream | kill.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | CREATE_OBJECT | 11 | 9 | 11 |
| 2 | BIND_OBJECT | 4 | 4 | 5 |
| 4 | SET_VIEWPORT_STATE | 1 | 1 | 2 |
| 5 | SET_FRAMEBUFFER_STATE | 1 | 1 | 2 |
| 6 | SET_VERTEX_BUFFERS | 12 | 12 | 2 |
| 7 | CLEAR | 1 | 1 | 2 |
| 8 | DRAW_VBO | 12 | 12 | 2 |
| 12 | SET_CONSTANT_BUFFER | 20 | 12 | 2 |
| 14 | SET_BLEND_COLOR | 1 | 1 | 1 |
| 22 | SET_POLYGON_STIPPLE | 1 | 1 | 1 |
| 28 | SET_SUB_CTX | 1 | 1 | 2 |
| 29 | CREATE_SUB_CTX | 1 | 1 | 1 |
| 31 | BIND_SHADER | 6 | 4 | 4 |
| | Total | 72 | 60 | 37 |

| Number | Object type | arith.stream | integer.stream | kill.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | BLEND | 1 | 1 | 1 |
| 2 | RASTERIZER | 1 | 1 | 2 |
| 3 | DSA | 1 | 1 | 1 |
| 4 | SHADER | 6 | 4 | 4 |
| 5 | VERTEX_ELEMENTS | 1 | 1 | 1 |
| 8 | SURFACE | 1 | 1 | 2 |
| | Total | 11 | 9 | 11 |

| ID | Request | arith.stream | integer.stream | kill.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | GET_CAPS | 1 | 1 | 1 |
| 2 | RESOURCE_CREATE | 13 | 13 | 4 |
| 4 | TRANSFER_GET | 1 | 1 | 2 |
| 5 | TRANSFER_PUT | 12 | 12 | 2 |
| 6 | SUBMIT_CMD | 1 | 1 | 2 |
| 7 | RESOURCE_BUSY_WAIT | 3 | 3 | 5 |
| 8 | CREATE_RENDERER | 1 | 1 | 1 |
| 9 | GET_CAPS2 | 1 | 1 | 1 |

These tables count the streams of the branch, loop, and derivative scenes in the same way.

| Number | Command | branch.stream | loop.stream | deriv.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | CREATE_OBJECT | 14 | 14 | 14 |
| 2 | BIND_OBJECT | 4 | 5 | 5 |
| 4 | SET_VIEWPORT_STATE | 1 | 1 | 2 |
| 5 | SET_FRAMEBUFFER_STATE | 1 | 1 | 2 |
| 6 | SET_VERTEX_BUFFERS | 10 | 8 | 4 |
| 7 | CLEAR | 1 | 1 | 2 |
| 8 | DRAW_VBO | 10 | 8 | 4 |
| 10 | SET_SAMPLER_VIEWS | 5 | 1 | 2 |
| 12 | SET_CONSTANT_BUFFER | 10 | 7 | 4 |
| 14 | SET_BLEND_COLOR | 1 | 1 | 1 |
| 18 | BIND_SAMPLER_STATES | 5 | 1 | 2 |
| 22 | SET_POLYGON_STIPPLE | 1 | 1 | 1 |
| 28 | SET_SUB_CTX | 1 | 1 | 2 |
| 29 | CREATE_SUB_CTX | 1 | 1 | 1 |
| 31 | BIND_SHADER | 6 | 6 | 4 |
| | Total | 71 | 57 | 50 |

| Number | Object type | branch.stream | loop.stream | deriv.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | BLEND | 1 | 1 | 1 |
| 2 | RASTERIZER | 1 | 1 | 2 |
| 3 | DSA | 1 | 1 | 1 |
| 4 | SHADER | 6 | 6 | 4 |
| 5 | VERTEX_ELEMENTS | 1 | 2 | 1 |
| 6 | SAMPLER_VIEW | 1 | 1 | 2 |
| 7 | SAMPLER_STATE | 2 | 1 | 1 |
| 8 | SURFACE | 1 | 1 | 2 |
| | Total | 14 | 14 | 14 |

| ID | Request | branch.stream | loop.stream | deriv.stream |
| ---: | :--- | ---: | ---: | ---: |
| 1 | GET_CAPS | 1 | 1 | 1 |
| 2 | RESOURCE_CREATE | 12 | 10 | 7 |
| 4 | TRANSFER_GET | 1 | 1 | 2 |
| 5 | TRANSFER_PUT | 11 | 9 | 6 |
| 6 | SUBMIT_CMD | 1 | 1 | 2 |
| 7 | RESOURCE_BUSY_WAIT | 4 | 4 | 8 |
| 8 | CREATE_RENDERER | 1 | 1 | 1 |
| 9 | GET_CAPS2 | 1 | 1 | 1 |

## Opcodes

This section lists the opcodes of the opcode scenes and the rules of their translation. The column "Scene" names the stream that holds the shader line. The TGSI page is the page "TGSI" of the Gallium documentation on docs.mesa3d.org. It gives the result of each opcode.

| Opcode | Scene | Shader line | Result |
| :--- | :--- | :--- | :--- |
| FSLT | arith row 0, kill | `0: FSLT TEMP[0].x, IN[0].xxxx, CONST[0].xxxx` | All 32 bits set when src0 < src1, else 0 |
| FSGE | arith row 0, kill | `3: FSGE TEMP[1].x, IN[0].yxxx, CONST[0].yxxx` | All 32 bits set when src0 >= src1, else 0 |
| FSEQ | arith row 0 | `8: FSEQ TEMP[4].x, TEMP[3].xxxx, CONST[0].zxxx` | All 32 bits set when src0 == src1, else 0. The compare is ordered, so a NaN gives 0. |
| FSNE | arith row 0 | `11: FSNE TEMP[5].x, TEMP[3].yxxx, CONST[0].wxxx` | All 32 bits set when src0 != src1, else 0. The compare is unordered, so a NaN gives all bits set. |
| SLT, SGE | none, TGSI page | `SLT TEMP[0], CONST[0].xxxx, CONST[0].yyyy` in `TestShaderCompareOpcodes` | 1.0 or 0.0 |
| UCMP | arith row 0, integer rows 0 and 1 | `1: UCMP TEMP[6].x, TEMP[0].xxxx, IMM[0].xxxx, IMM[0].yyyy` | src1 when the 32 bits of src0 are not 0, else src2 |
| SSG | arith row 1 | `2: SSG TEMP[1], TEMP[0]` | -1.0, 0.0, or 1.0 for each component |
| POW | arith row 2 | `0: POW OUT[0].x, IN[0].xxxx, CONST[0].xxxx` | src0.x to the power src1.x, in each component |
| EX2 | arith row 2 | `1: EX2 TEMP[0].x, IN[0].yyyy` | 2 to the power src.x, in each component |
| DIV | arith row 2, kill | `4: DIV OUT[0].z, CONST[0].zzzz, TEMP[1].xxxx` | src0 / src1 |
| UADD | integer, all rows | `0: UADD TEMP[0].x, CONST[0].xxxx, IMM[0].xxxx` | Sum of the 32 bits, with wrap |
| ISGE | integer rows 0 and 1 | `1: ISGE TEMP[1].x, CONST[0].xxxx, IMM[0].yyyy` | Signed compare, all bits set or 0 |
| ISLT | integer rows 0 and 1 | `2: ISLT TEMP[2].xy, TEMP[0].xxxx, IMM[0].zwzz` | Signed compare, all bits set or 0 |
| AND | integer rows 0 and 1, kill | `3: AND TEMP[3].x, TEMP[2].yxxx, TEMP[1].xxxx` | Bitwise and |
| OR | integer rows 0 and 1, kill | `5: OR TEMP[5].x, TEMP[2].xxxx, TEMP[4].xxxx` | Bitwise or |
| I2F | integer rows 0 and 1 | `10: I2F TEMP[6].x, TEMP[0].xxxx` | Signed integer to float |
| SHL | integer rows 2 and 3 | `0: SHL TEMP[0].x, CONST[0].xxxx, IMM[0].xxxx` | Shift left by the low 5 bits of src1 |
| USHR | integer rows 2 and 3 | `2: USHR TEMP[2].x, TEMP[1].xxxx, IMM[0].xxxx` | Shift right by the low 5 bits of src1, with zeros from the left |
| DCL ADDR | integer rows 2 and 3 | `DCL ADDR[0]` | One address register |
| UARL | integer rows 2 and 3 | `3: UARL ADDR[0].x, TEMP[2].xxxx` | The 32 bits of src0 in ADDR |
| `CONST[ADDR[0].x]` | integer rows 2 and 3 | `4: MOV OUT[0], CONST[ADDR[0].x]` | Section "Indirect CONST reads" |
| `CONST[ADDR[0].x+3]` | none | `MOV TEMP[0], CONST[ADDR[0].x+3].yyyy` in `TestShaderAddress` | Section "Indirect CONST reads" |
| KILL_IF | kill | `6: KILL_IF -TEMP[5].xxxx` | Discard when one component is below 0. The values -0.0 and NaN are not below 0. |
| IN POSITION | kill | `DCL IN[0], POSITION, LINEAR` with FS_COORD_ORIGIN LOWER_LEFT | Section "Kill scene" |
| UIF | branch rows 0 to 2, loop, deriv | `1: UIF TEMP[2].xxxx :5` | Runs the block when the 32 bits of src0.x are not 0. Section "Blocks" |
| ELSE | branch rows 0 to 2 | `5: ELSE :10` | Runs the block when the UIF does not |
| ENDIF | branch rows 0 to 2, loop, deriv | `10: ENDIF` | Ends the block of UIF or ELSE |
| BGNLOOP | loop rows 0 to 2 | `2: BGNLOOP :0` | Starts a loop. Section "Blocks" |
| BRK | loop rows 0 to 2 | `6: BRK` inside `5: UIF TEMP[4].xxxx :7` | Ends the inner loop |
| ENDLOOP | loop rows 0 to 2 | `17: ENDLOOP :0` | Goes back to the BGNLOOP |
| IMIN | loop rows 0 and 2 | `3: IMIN TEMP[3].x, CONST[0].xxxx, IMM[0].yyyy` | Signed minimum |
| TXB in a branch | branch row 0 | `4: TXB OUT[0], TEMP[1], SAMP[0], 2D` inside `1: UIF` | Keeps the level of detail of the derivatives |
| TEX in a branch | branch rows 1 and 2, deriv | `2: TEX OUT[0], IN[0].xyyy, SAMP[0], 2D` inside `1: UIF` | Keeps the level of detail of the derivatives |
| TEX in a loop | loop row 1 | `13: TEX TEMP[8], TEMP[0], SAMP[0], 2D` inside `3: BGNLOOP` | Reads level 0. Section "Samples inside a loop" |
| KILL_IF in a branch | branch row 1 | `6: KILL_IF -TEMP[3].xxxx` inside `3: ELSE` | As KILL_IF |
| KILL_IF in a loop | loop row 2 | `12: KILL_IF -TEMP[6].xxxx` inside `2: BGNLOOP` | As KILL_IF |
| DDX | deriv | `3: DDX TEMP[6].x, TEMP[3].xxxx`, and `18: DDX TEMP[16].x, TEMP[15].xxxx` inside `15: UIF` | Derivative along the x of the target. Section "DDY" |
| DDY | deriv | `7: DDY TEMP[10].x, TEMP[9].xxxx`, and `21: DDY TEMP[19].x, TEMP[18].xxxx` inside `15: UIF` | Derivative along the rows of the target. Section "DDY" |

No recording holds the opcodes of the next table. The TGSI page gives their results, and the tests `TestShaderIntegerOpcodes`, `TestShaderMathOpcodes`, and `TestShaderEdgeOpcodes` run them in both stages. Android 16 sends NOT when a click starts on a list entry.

| Opcode | Result |
| :--- | :--- |
| NOT, XOR | Bitwise not, bitwise exclusive or |
| INEG, IABS, ISSG | Negative value, absolute value, and sign of a signed integer. INEG and IABS of the sign bit give the sign bit |
| UMUL, UMAD | Low 32 bits of the product, and of the product plus src2 |
| UDIV, UMOD | Unsigned quotient and remainder. A divisor of 0 gives all bits set |
| IDIV, MOD | Signed quotient toward zero, and a remainder with the sign of src0. The page gives no result for a divisor of 0. The translation gives src0 for IDIV and 0 for MOD |
| IMAX, UMAX, UMIN | Signed maximum, unsigned maximum, unsigned minimum |
| ISHR | Shift right by the low 5 bits of src1, with copies of the sign bit from the left |
| USLT, USGE, USEQ, USNE | Unsigned compare, all bits set or 0 |
| U2F | Unsigned integer to float |
| F2I, F2U | Float to integer, toward zero. The page gives no result for a NaN or a value outside the range. The translation gives the nearest limit that a float holds. A NaN gives the sign bit for F2I and 0 for F2U |
| SEQ, SNE, SGT, SLE | 1.0 or 0.0 |
| TRUNC, CEIL, ROUND | Integer toward zero, next integer above, and nearest integer. ROUND of a half gives the even integer |
| SQRT, LG2, SIN, COS | Function of src.x, in each component |
| CONT | Starts the next iteration of the inner loop. `TestShaderLoops` runs it |

The shader lines of UIF, ELSE, ENDIF, and TXB come from the program of branch row 0. The lines of BGNLOOP, BRK, ENDLOOP, and IMIN come from the program of loop row 0. No recording holds SLT, SGE, or an indirect index with an offset. Mesa writes FSLT and FSGE for the compares of OpenGL ES 2.0 on `Caps("ggfx")`. No recording and no shader captured from an Android 16 guest holds IF or CONT.

### Blocks

UIF, ELSE, ENDIF, BGNLOOP, BRK, CONT, and ENDLOOP make blocks. UIF reads the 32 bits of src0.x as an integer, as the TGSI page gives it. So 1, which is a subnormal float, takes the branch, and the sign bit, which is -0.0, takes the branch too. Mesa writes a label after UIF, ELSE, BGNLOOP, and ENDLOOP, such as `:5`. The label is the number of an instruction. The parser reads it as a number from 0 to 4095 and does not use it, because the blocks give the structure.

| Opcode | WGSL text |
| :--- | :--- |
| UIF | `if ((t0.xxxx).x != 0u) {` |
| ELSE | `} else {` |
| ENDIF, ENDLOOP | `}` |
| BGNLOOP | `loop { if (lc >= 65536u) { break; } lc += 1u;` |
| BRK | `break;` |
| CONT | `continue;` |

Each shader invocation has a budget of 65536 loop iterations. All loops of the invocation share one counter, `lc`. The shader declares it with the value 0, and no BGNLOOP sets it again. Each iteration of any loop starts with `if (lc >= 65536u) { break; }` and then adds 1 to `lc`. When the budget is spent, each open loop ends at the start of its next iteration, as BRK ends it. A CONT goes to that start too, so it cannot leave the budget. So one invocation runs at most 65536 loop iterations in all, and a guest loop without a BRK cannot stop the GPU for longer.

GL defines no result for a loop that does not end, so this rule is the oracle of the loop tests that spend the budget. `TestShaderLoops` draws these programs in both stages:

| Program | Result |
| :--- | :--- |
| A loop without BRK | 65536 iterations |
| An outer loop with a BRK after 2 iterations, and an inner loop without BRK | The inner loop runs 65535 iterations, and the outer loop runs 1 |
| A loop without BRK, and then a loop with a BRK after 3 iterations | 65536 iterations of the first loop and 0 of the second |
| Three nested loops without BRK, each with a count in each iteration | 65536 iterations of the three loops together |
| A loop with a CONT and without BRK | 65536 iterations |
| An inner loop with only a CONT, in an outer loop without BRK | The rest of the outer loop runs 1 time |

With a counter that BGNLOOP sets to 0, the inner loop of the second program runs 65536 iterations, and the three nested loops run 65538.

The parser and the writer refuse a structure that does not nest:

* ELSE or ENDIF without an open UIF, ENDLOOP without an open BGNLOOP
* A block end that does not close the inner block, such as ENDIF for an open BGNLOOP
* A second ELSE for one UIF
* BRK or CONT outside a loop
* END with an open block
* A nesting depth of UIF and BGNLOOP blocks above 32

The limit bounds the size of the WGSL text. It does not bound the time of the HLSL compiler, which about doubles for each nested loop. `TestParseFlowDepth` accepts 32 nested blocks in both stages and refuses 33.

### Samples inside a loop

The HLSL compiler (D3DCompile) refuses a sample with derivatives inside a loop whose number of iterations differs between pixels. A loop with a TEX and a BRK on a varying value gave `error X3511: unable to unroll loop, loop does not appear to terminate in a timely manner`. So TEX and TXB inside a loop read level 0 with `textureSampleLevel`, and TXB ignores its bias there. Outside a loop and inside a branch, TEX and TXB keep the level of detail of the derivatives.

Each view has one level, so level 0 differs from OpenGL only in the choice between the min filter and the mag filter. Level 0 uses the mag filter. OpenGL uses the min filter when the texture is smaller on the screen than in texels. So the two differ only when the min filter and the mag filter differ. `TestShaderSampleLevel` draws a 16 x 16 texture into an 8 x 8 target with the min filter LINEAR and the mag filter NEAREST. Outside a loop and inside a branch, the pixel is the linear value 150. Inside a loop, it is the nearest texel 200, and OpenGL gives 150. With equal filters, all three give the same pixel. The samples of the loop scene use NEAREST filters, so they are equal to OpenGL.

The parser and the writer refuse a DDX or a DDY inside a loop, also inside a branch of a loop. A derivative reads the values of the other pixels of a 2 x 2 quad. The pixels of a quad can leave a loop after different iterations, so a neighbor can have no value to read. The reason is `DDX inside the BGNLOOP of instruction 0 is not supported: the pixels of a quad can leave a loop after different iterations`. A DDX or a DDY after the end of a loop is accepted. No recording and no shader captured from an Android 16 guest holds a derivative inside a loop.

### Rounding in a shader with a loop

The HLSL compiler (D3DCompile) can remove a rounding step in a shader with nested loops. Its optimizer takes some values that the loops change for whole numbers, such as the sum of 0 and many times 0.25. It then removes `floor`, `frac`, `trunc`, `ceil`, and `round`, and it replaces a conversion to a signed integer and back by the value itself. The compiler gives no error, and the pixels are wrong on WARP and on the hardware device. The Unity issue tracker describes the same defect in [this report](https://issuetracker.unity3d.com/issues/parameter-for-frac-in-surface-shaders-ignores-increments-inside-nested-loops).

So a shader with a loop rounds with integer operations on the bits of the value, and the result does not depend on the optimizer. FLR, FRC, TRUNC, CEIL, ROUND, and F2I call the functions `floor_bits`, `fract_bits`, `trunc_bits`, `ceil_bits`, and `round_bits` (`virgl/internal/tgsi/wgsl_round.go`). F2I calls `trunc_bits` before the conversion. F2U stays as it is, because no test program showed the defect for it. A shader without a loop uses the functions of WGSL, and its text does not hold these functions.

`TestShaderRoundInLoops` rounds a value that grows by 0.25 in an inner loop. With the functions of WGSL, 16 of its 20 cases fail. `TestShaderRoundBits` compares all bits of the results for 16 operands with the package `math`. No shader captured from an Android 16 guest rounds a value in a shader with a loop.

The functions cost time in the HLSL compiler. These are processor times on a Ryzen 7 3700X. A shader with 12 roundings of four components in 3 loops took 0.4 seconds in place of 0.2 seconds. A shader with 100 roundings in 10 loops took 8.1 seconds in place of 1.4 seconds.

### DDY

DDX is `dpdx` and DDY is `dpdy` of WGSL. The TGSI page leaves open the direction of DDY. The derivative scene gives it. In the framebuffer object, the viewport scale y is 32, so `uv.y` grows by 1/64 for each row of the resource. CONST[1].x is 1, and green is 0.5 + 2 * DDY(p.x) = 143, so DDY(p.x) is 2/64. In the pbuffer, the viewport scale y is -32, so `uv.y` falls by 1/64 for each row. CONST[1].x is -1, and DDY(-p.x) gives the same green 143. So DDY is the derivative along the growing rows of the resource, for both signs. On Direct3D, `dpdy` is the derivative along the growing rows of the render target. `TestDerivStream` compares both reads with tolerance 0. With DDY written as `-dpdy`, green is 112 and blue is 159.

### Register bits

Each TEMP, OUT, and ADDR register and each immediate holds 32 bits in each component, as `vec4<u32>`. The constant buffer holds `vec4<u32>` too. A float opcode reads its sources with `bitcast<vec4<f32>>` and writes its result with `bitcast<vec4<u32>>`. An integer opcode reads and writes the bits as they are. A MOV without a sign, an absolute value, or `_SAT` copies the bits. So an integer, a NaN, a subnormal float, and -0.0 keep their bits through MOV, a partial write mask, and the constant buffer. An IN register holds floats. `TestShaderBits` verifies these rules in both stages.

### Indirect CONST reads

The decoder accepts the indexes `CONST[ADDR[n].c]`, `CONST[ADDR[n].c+k]`, and `CONST[ADDR[n].c-k]`, also after a first dimension, as in `CONST[0][ADDR[0].x+1]`. The index is ADDR[n].c plus k, as a 32-bit integer with wrap. Let N be the last declared CONST register plus 1.

| Index | Value |
| :--- | :--- |
| 0 to N - 1 | The CONST register of the index |
| Below 0 or at N and above | (0, 0, 0, 0) |

A read outside the range does not fault, and the draw continues. With `DCL CONST[0..7]`, the indexes -1 and 10000 read (0, 0, 0, 0). `TestShaderAddress` verifies these values, the offsets +3 and -3, ADDR[0].y, and ADDR[1] in both stages. The vertex shader keeps its system vector after the last CONST register, and an indirect read never reads it.

### Refusals

The parser refuses these opcodes with a reason. The CREATE_OBJECT of the shader fails, and the context continues. `TestShaderRefusals` creates and draws a valid shader after each refusal.

| Opcode | Reason |
| :--- | :--- |
| IF | `opcode IF is a branch on a float value, which the translation does not support` |
| An opcode outside the table of the parser, such as BREV | `unknown opcode "BREV"` |

The parser also refuses these forms:

* A sign or an absolute value on an integer source. All three sources of UCMP are integers, and the source of UIF is an integer.
* `_SAT` on an opcode with an integer result or without a result, such as UIF.
* An ADDR destination on an opcode other than UARL, and a UARL destination other than ADDR.
* KILL_IF, DDX, and DDY in a vertex shader.
* DDX and DDY inside a loop. Section "Samples inside a loop" gives the reason.
* An indirect index on a file other than CONST, and ADDR as a direct source.
* A structure of blocks that section "Blocks" refuses, with the reason, such as `ELSE has no open UIF` or `nesting depth 33 is above 32`.
* A label that is not a number from 0 to 4095, and a label after an opcode other than UIF, ELSE, BGNLOOP, and ENDLOOP.

The writer refuses a fragment shader that reads IN POSITION without the property FS_COORD_ORIGIN LOWER_LEFT. It gives the refusal when a draw translates the shader.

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

The decoder ignores S0 bits 19 to 31 and word 4 bits 16 to 31, because no step sets them. BIND_SAMPLER_STATES accepts only start slot 0, because no recording has another value. A draw drops the compare mode of a view of a color texture. It refuses the compare mode of a view of a depth texture, as section "Limits of the depth and stencil state" gives.

## Depth and stencil scenes

The arguments `stencil`, `depth`, `dsclear`, `dsafields`, `stencilref`, `stencilref2`, `depthtex`, `offset`, and `offset2` of the triangle program draw the scenes of this section. Each scene draws quads of one color at one depth into a framebuffer object first. Then it draws the scene again into a 64 x 64 pbuffer surface with depth 24 and stencil 8, as the kill scene does. The `stencilref2` and `offset2` scenes draw into the framebuffer object only. The program prints every fourth pixel, and the line `pbuffer` starts the second list.

The pixels of each `.txt` file equal the pixels of its `_llvmpipe.txt` file. The two lists of each file are equal. `TestDepthStencilStreams` replays `stencil.stream`, `depth.stream`, `dsclear.stream`, `dsafields.stream`, `stencilref.stream`, `depthtex.stream`, and `offset.stream` on WARP and on the hardware device. Each pixel of both reads must be equal, with the tolerance 0. `TestStencilRef2Refused` replays `stencilref2.stream` and expects the refusal of section "Limits of the depth and stencil state". `TestOffset2Refused` replays `offset2.stream` and expects its refusal of the same section.

### Masks and formats

`Caps("ggfx")` claims one depth format: 20 (S8_UINT_Z24_UNORM). The decoder backs it with a typeless 24-bit depth and 8-bit stencil texture. The texture has a depth-stencil view, and the sampler view bind adds a shader resource view of the depth bits.

| Mask | Formats |
| :--- | :--- |
| Sampler | 1, 2, 20, 64, 67, 94, 134 |
| Render | 1, 2, 67, 134 |
| Depth and stencil | 20 |
| Readback and scanout | none |

Mesa picks format 20 for each depth and stencil resource of the scenes:

| GL object | Scene | RESOURCE_CREATE line of the stream |
| :--- | :--- | :--- |
| `GL_STENCIL_INDEX8` renderbuffer | stencil | `handle 2 target 2 format 20 bind 0x1 size 64x64x1` |
| `GL_DEPTH_COMPONENT16` renderbuffer | depth | `handle 2 target 2 format 20 bind 0x1 size 64x64x1` |
| `GL_DEPTH24_STENCIL8_OES` renderbuffer | dsclear | `handle 2 target 2 format 20 bind 0x1 size 64x64x1` |
| `GL_DEPTH_COMPONENT` texture of `GL_UNSIGNED_INT` | depthtex | `handle 3 target 2 format 20 bind 0x9 size 64x64x1` |
| Depth buffer of the pbuffer | each scene except stencilref2 and offset2 | `handle 10 target 2 format 20 bind 0x1 size 64x64x1` in depth.stream |

The argument `configs` prints the EGL configs of these masks to `configs.txt`, and it draws nothing. The display has four configs. Configs 1 and 2 are RGBA 8 8 8 8, and configs 3 and 4 are RGBX 8 8 8 0. Configs 2 and 4 have depth 24 and stencil 8. `eglChooseConfig` for RGBA 8 8 8 8, stencil 8, a pbuffer, and OpenGL ES 2 gives config 2, which has depth 24 and stencil 8.

The `configs` argument also prints the names of `GL_EXTENSIONS`, one name on each line. The list has 66 names. It holds `GL_OES_depth_texture`, `GL_OES_packed_depth_stencil`, and `GL_EXT_shadow_samplers`. So a guest can sample a depth texture with a compare mode, which the decoder refuses. Section "Limits of the depth and stencil state" gives the refusal.

### Streams recorded again for the masks

The new masks change two bytes of each capability reply. So the streams of the earlier sections were recorded again with the new `caps_v2.bin`. The table gives each changed file and the reason.

| File | Change |
| :--- | :--- |
| `caps_v2.bin` | Byte 6 changes from 0x00 to 0x10: word 0 of the sampler mask gets bit 20. Byte 134 changes from 0x3c to 0x10: word 0 of the depth and stencil mask keeps bit 20 only. |
| `clear.stream`, `triangle.stream`, `scene.stream`, `texture.stream`, `arith.stream`, `integer.stream`, `kill.stream`, `branch.stream`, `loop.stream`, `deriv.stream` | The GET_CAPS2 reply (record 4) and the GET_CAPS reply (record 6) hold the new bytes, at bytes 14 and 142 of each reply. Every other byte of each stream is equal. |

The `.txt` files, the `_llvmpipe.txt` files, and `probe.stream` did not change. `probe.stream` uses the capabilities of `virgl_test_server`.

The offset scenes and the extension names came later. After them, each scene was recorded again with the same `caps_v2.bin`. Each earlier `.stream` file and `.txt` file stayed equal, byte for byte. Only `configs.txt` changed: it gained the extension names.

### Streams recorded again for the texture sizes and format 53

The decoder refuses 3D textures and cube maps, but the set reported the sizes 256 and 4096 for them. With the size 0, Mesa uses 256 and 4096 too, so the set now reports the size 1. The end of `configs.txt` shows the effect: Mesa answers a cube map of 16 x 16 and a 3D texture of 8 x 8 x 8 with the error 0x501, `GL_INVALID_VALUE`. The stream of that run, which this directory does not keep, holds no request for them.

The vertex buffer mask lacked format 53, which the decoder draws. The mask now holds each format that the decoder draws.

Every scene was recorded again with the new `caps_v2.bin`. In each `.stream` file except `probe.stream`, the GET_CAPS2 reply (record 4) holds the new sizes at bytes 496 and 500. That reply and the GET_CAPS reply (record 6) hold the new bit of the mask at byte 210. Every other byte is equal. The `.txt` files did not change, except `configs.txt`, which gained the sizes and the two errors.

### Limits of varyings and uniforms

The `configs` argument also prints two numbers. `GL_MAX_VARYING_VECTORS` is 16. Mesa also reported 16 for test sets with 8 and 12 in the word `max_vertex_outputs`, so this word does not give the number. `GL_MAX_VERTEX_UNIFORM_VECTORS` is 4096, but the set gives 4095. The decoder needs one vector for itself, so it refuses a vertex shader with 4096 uniform vectors.

These two lines came later than the other lines of `configs.txt`. After them, each scene was recorded again. No other file changed.

### Stencil scene

The `stencil` argument clips in the style of HWUI. The framebuffer object has a `GL_STENCIL_INDEX8` renderbuffer. With the color writes off, the scene writes the stencil value 1 in the pixels 8 to 39 with ALWAYS and REPLACE. Then it draws the pixels 24 to 55 with EQUAL 1 and INCR, so the overlap holds 2. A red quad draws where the stencil is 1, and a green quad draws where it is 2.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 0 0 255 | Stencil 0 |
| 10 10 | 255 0 0 255 | Clip 1 only: stencil 1 |
| 30 30 | 0 255 0 255 | Clip 2 inside clip 1: INCR gives 2 |
| 50 50 | 0 0 0 255 | Clip 2 outside clip 1: EQUAL 1 fails, so INCR does not run |

### Depth scene

The `depth` argument draws into a framebuffer object with a `GL_DEPTH_COMPONENT16` renderbuffer, which Mesa makes as format 20. It clears the depth to 1. Then it draws three quads with LESS and the depth write on. The red quad has the depth 0.5 and covers the pixels 0 to 39. The green quad has the depth 0.25 and covers the pixels 24 to 63. The blue quad has the depth 0.75 and covers the pixels 16 to 47. A yellow quad at 0.5 follows with GEQUAL and the depth write off. A magenta quad at 0.4 on the right half follows with LESS. A cyan quad on the left half has the depth range 0 to 0.5 and the NDC z 0.6, so its depth is 0.4.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 0 255 255 255 | Cyan over red: the depth range 0 to 0.5 gives 0.4, below 0.5 |
| 34 2 | 255 0 255 255 | Magenta over red: the yellow quad wrote no depth, so 0.5 stays |
| 30 30 | 255 255 0 255 | Yellow over green: GEQUAL passes at 0.25, and cyan at 0.4 fails |
| 18 42 | 0 255 255 255 | Cyan over blue at 0.75 |

### Clear scene

The `dsclear` argument clears the color, the depth to 0.25, and the stencil to 0x5a with one CLEAR. Four columns of 16 pixels in the lower half test both values. The columns have LESS at 0.2 with EQUAL 0x5a, LESS at 0.3, EQUAL 0x5b, and GREATER at 0.3. Then the scene clears the stencil alone to 0x33 and the depth alone to 0.75. The upper half tests these values: LESS at 0.6 with EQUAL 0x33, LESS at 0.8, EQUAL 0x5a, and GREATER at 0.8.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 255 0 0 255 | Depth 0.25 and stencil 0x5a pass |
| 18 2 | 0 0 0 255 | LESS at 0.3 fails against 0.25 |
| 34 2 | 0 0 0 255 | EQUAL 0x5b fails against 0x5a |
| 50 2 | 0 255 0 255 | GREATER at 0.3 passes against 0.25 |
| 2 34 | 0 0 255 255 | Depth 0.75 and stencil 0x33 pass |
| 34 34 | 0 0 0 255 | EQUAL 0x5a fails: the stencil clear wrote 0x33 |
| 50 34 | 255 255 255 255 | GREATER at 0.8 passes against 0.75 |

### Field scene

The `dsafields` argument draws one test for each value of each field of the DSA state. The tests fill a grid of 8 x 8 cells of 8 x 8 pixels. A test that passes writes green. At the end, eight draws with EQUAL, the value mask 2^k, and the blend ONE, ONE show the stencil value of each pixel in red. The comment of `draw_dsafields` in `record/triangle.c` gives the eight rows.

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 14 2 | 0 255 0 255 | Row 0, LESS at 0.5 passes against 0.75 |
| 14 6 | 0 0 0 255 | Row 0, LESS at 0.5 fails against 0.25 |
| 18 10 | 129 0 0 255 | Row 1, EQUAL 0x80 fails against 0x81 |
| 42 18 | 255 0 0 255 | Row 2, INVERT as the fail operation changes 0x00 to 0xff |
| 46 30 | 0 0 0 255 | Row 3, INVERT as the depth fail operation changes 0xff to 0x00 |
| 2 42 | 15 255 0 255 | Row 5, EQUAL 0x0f with the value mask 0xff passes against 0x0f |
| 38 42 | 90 0 0 255 | Row 5, REPLACE with the write mask 0xff writes 0x5a |
| 6 50 | 90 255 0 255 | Row 6, the front face: ALWAYS and REPLACE |
| 38 50 | 255 0 0 255 | Row 6, the back face: NEVER and INVERT on fail |
| 2 58 | 0 0 0 255 | Row 7, the depth write was on, so LESS at 0.4 fails against 0.25 |
| 10 58 | 0 255 0 255 | Row 7, the depth write was off, so LESS at 0.4 passes against 1 |

### Reference scenes

The `stencilref` argument writes the references 1, 2, 3, and 4 into four columns of 16 pixels with REPLACE. Then the lower half draws red, green, blue, and yellow with EQUAL and each reference. The upper half draws white with LESS and the reference 2, so it passes where the stencil is 3 or 4. Both faces have the same reference.

The `stencilref2` argument gives the front face the reference 1 and the back face the reference 2 with `glStencilFuncSeparate`. It draws a front face on the left half and a back face on the right half, with ALWAYS and REPLACE. Then it shows the stencil in red.

| Stream | Pixel | Value | What it shows |
| :--- | :--- | :--- | :--- |
| stencilref | 2 2 | 255 0 0 255 | EQUAL 1 in column 0 |
| stencilref | 50 2 | 255 255 0 255 | EQUAL 4 in column 3 |
| stencilref | 18 34 | 0 0 0 255 | LESS 2 fails against the stencil 2 |
| stencilref | 34 34 | 255 255 255 255 | LESS 2 passes against the stencil 3 |
| stencilref2 | 2 2 | 1 255 0 255 | The front face wrote the reference 1 |
| stencilref2 | 34 2 | 2 0 255 255 | The back face wrote the reference 2 |

### Depth texture scene

The `depthtex` argument draws the depths 0.2, 0.4, 0.6, and 0.8 into the four quadrants of a 64 x 64 `GL_DEPTH_COMPONENT` texture. The texture is the depth attachment of its own framebuffer object, and the DSA has ALWAYS with the depth write on. Then the scene samples the texture on a quad over the target, with NEAREST filters. The view has format 20 and the swizzle 0xa00, which gives (R, R, R, ONE). So the sample is (d, d, d, 1).

| Pixel | Value | What it shows |
| :--- | :--- | :--- |
| 2 2 | 51 51 51 255 | Depth 0.2 |
| 34 2 | 102 102 102 255 | Depth 0.4 |
| 2 34 | 153 153 153 255 | Depth 0.6 |
| 34 34 | 204 204 204 255 | Depth 0.8 |

### Offset scenes

The `offset` argument draws into a framebuffer object with a `GL_DEPTH_COMPONENT16` renderbuffer. It clears the depth to 1 and draws a red quad at the depth 0.5 with LESS. Then it turns the depth test off and `GL_POLYGON_OFFSET_FILL` on. A green quad on the left half has `glPolygonOffset(-1, -1)`. A blue quad on the upper right quarter has `glPolygonOffset(2, 0.5)`. Without the depth test, the offset changes no pixel, so the decoder draws both quads.

The `offset2` argument draws a decal. It clears the depth to 1 and draws a red quad at the depth 0.5 with LESS. A green quad on the left half follows at the same depth, with `GL_POLYGON_OFFSET_FILL` and `glPolygonOffset(-1, -1)`. The offset moves the green quad to the front, so LESS passes. The decoder does not give the offset to Direct3D 11, so it refuses the green draw.

| Stream | Pixel | Value | What it shows |
| :--- | :--- | :--- | :--- |
| offset | 2 2 | 0 255 0 255 | The green quad with the offset and without the depth test |
| offset | 34 2 | 255 0 0 255 | The red quad |
| offset | 34 34 | 0 0 255 255 | The blue quad with the offset and without the depth test |
| offset2 | 2 2 | 0 255 0 255 | The decal: LESS passes at the same depth with the offset |
| offset2 | 34 2 | 255 0 0 255 | The red quad without the decal |

### Fields of the depth and stencil commands

Each field below has a recording that changes only that field, or a line that holds its value. `TestDSAFieldPositions` decodes 47 DSA objects of `dsafields.stream` and compares each one with the state that the scene gives. The DSA object has the words [handle, S0, S1, S2, alpha reference]. S1 is the front face, and S2 is the back face.

| Command | Field | Word and bits | Scene | Line of the stream |
| :--- | :--- | :--- | :--- | :--- |
| SURFACE | Depth surface of format 20 | Words 1 and 2 | each scene | `CREATE SURFACE 0x4 0x2 0x14 0x0 0x0` |
| SET_FRAMEBUFFER_STATE | Depth surface handle | Word 1 | each scene | `FB 0x1 0x4 0x1` |
| CLEAR | Depth, stencil, and color 0 | Word 0 bits 0, 1, and 2 | dsclear | `CLEAR 0x7`, then `CLEAR 0x2` and `CLEAR 0x1` |
| CLEAR | Depth value | Words 5 and 6, a float64, low word first | dsclear | `CLEAR 0x7 0x0 0x0 0x0 0x3f800000 0x0 0x3fd00000 0x5a` (0.25) |
| CLEAR | Stencil value | Word 7 | dsclear | `CLEAR 0x2 0x0 0x0 0x0 0x3f800000 0x0 0x3fd00000 0x33` (0x33) |
| DSA | Depth test | S0 bit 0 | dsafields row 0 | `CREATE DSA 0x9 0x1 0x0 0x0 0x0` (NEVER) |
| DSA | Depth write | S0 bit 1 | dsafields row 7 | `CREATE DSA 0x37 0x7 0x0 0x0 0x0` (LESS with the write) |
| DSA | Depth function | S0 bits 2 to 4 | dsafields row 0 | S0 0x1, 0x5, 0x9, 0xd, 0x11, 0x15, 0x19, and 0x1d: NEVER to ALWAYS |
| DSA | Stencil test | S1 bit 0 | stencil | `CREATE DSA 0x5 0x0 0x1fffe10f 0x1fffe10e 0x0` |
| DSA | Stencil function | S1 bits 1 to 3 | dsafields row 1 | S1 0x1fffe001 to 0x1fffe00f: NEVER to ALWAYS |
| DSA | Fail operation | S1 bits 4 to 6 | dsafields row 2 | S1 0x1fffe011 (ZERO) and 0x1fffe071 (INVERT) |
| DSA | Pass operation | S1 bits 7 to 9 | dsafields row 4 | S1 0x1fffe08f (ZERO) and 0x1fffe38f (INVERT) |
| DSA | Depth fail operation | S1 bits 10 to 12 | dsafields row 3 | S1 0x1fffe40f (ZERO) and 0x1ffffc0f (INVERT) |
| DSA | Value mask | S1 bits 13 to 20 | dsafields row 5 | S1 0x1ffe0005 (0xf0), 0x1fe00005 (0x00), and 0x1fe1e005 (0x0f) |
| DSA | Write mask | S1 bits 21 to 28 | dsafields row 5 | S1 0x1ffe10f (0x0f), 0x1e1fe10f (0xf0), and 0x1fe10f (0x00) |
| DSA | Back face | S2, with the bits of S1 | dsafields row 6 | `CREATE DSA 0x36 0x1f 0x1fffe10f 0x1fffe071 0x0` |
| DSA | One face for both | S2 bit 0 is 0, and S2 copies S1 | stencil | `CREATE DSA 0x5 0x0 0x1fffe10f 0x1fffe10e 0x0` |
| SET_STENCIL_REF | Front reference | Word 0 bits 0 to 7 | stencilref2 | `SREF 0x201` (1) |
| SET_STENCIL_REF | Back reference | Word 0 bits 8 to 15 | stencilref2 | `SREF 0x201` (2) |
| SET_VIEWPORT_STATE | Depth scale and translate | Words 3 and 6 | depth | `VIEWPORT 0x0 0x42000000 0x42000000 0x3e800000 0x42000000 0x42000000 0x3e800000` (0.25 and 0.25 for the range 0 to 0.5) |
| SAMPLER_VIEW | Depth view | Word 2 0x14 and word 5 0xa00 | depthtex | `CREATE SVIEW 0xd 0x3 0x14 0x0 0x0 0xa00` |
| SAMPLER_STATE | Compare mode off | S0 bit 15 | depthtex | `CREATE SSTATE 0xe 0x31012 0x0 0x0 0x447a0000 0x0 0x0 0x0 0x0` |
| RASTERIZER | Polygon offset of filled triangles | S0 bit 20 | offset | `CREATE RS 0x7 0x200000c2 0x3f800000 0x0 0xffff 0x3f800000 0x0 0x0 0x0` (off) and `CREATE RS 0xa 0x201000c2 0x3f800000 0x0 0xffff 0x3f800000 0xbf800000 0xbf800000 0x0` (on) |
| RASTERIZER | Units of `glPolygonOffset` | Word 6, a float32 | offset | `CREATE RS 0xb 0x201000c2 0x3f800000 0x0 0xffff 0x3f800000 0x3f000000 0x40000000 0x0` (0.5) |
| RASTERIZER | Factor of `glPolygonOffset` | Word 7, a float32 | offset | `CREATE RS 0xb 0x201000c2 0x3f800000 0x0 0xffff 0x3f800000 0x3f000000 0x40000000 0x0` (2) |

The functions use the numbers NEVER 0, LESS 1, EQUAL 2, LEQUAL 3, GREATER 4, NOTEQUAL 5, GEQUAL 6, and ALWAYS 7. The operations use KEEP 0, ZERO 1, REPLACE 2, INCR 3, DECR 4, INCR_WRAP 5, DECR_WRAP 6, and INVERT 7. INCR and DECR stop at 255 and 0. The decoder ignores the alpha reference and S0 bits 5 to 31, except the alpha test bit 8, which it refuses.

The RASTERIZER words count the handle as word 0. `glPolygonOffset(2, 0.5)` proves the order of words 6 and 7. The pbuffer draws of the scene give the same bit and words in `CREATE RS 0x11` and `CREATE RS 0x12`. OpenGL ES 2.0 has `GL_POLYGON_OFFSET_FILL` only, so no scene shows the two other offset bits. These bits apply to polygons that the fill mode turns into points or lines, and the decoder refuses each such fill mode. No offset bit applies to a draw of points or lines. `TestRasterizerOffsetFields` decodes the RASTERIZER objects of `offset.stream`.

### Limits of the depth and stencil state

Direct3D 11 cannot run some states that GL ES accepts. The decoder refuses each of these draws with a reason, and it does not change the picture.

| State | Rule of the decoder |
| :--- | :--- |
| Two stencil faces | Direct3D 11 has one reference, one value mask, and one write mask. When S2 bit 0 is 1, the two faces must have the same reference and masks for a draw of triangles. The functions and the operations can differ. `stencilref2.stream` has the references 1 and 2, and the decoder refuses its first draw. |
| Back face without the front face | A DSA with S2 bit 0 and without S1 bit 0 is refused for a draw of triangles. |
| Size of the depth surface | A draw needs a depth surface of the size of the color surface. GL limits a draw to the intersection of the attachments, so the decoder refuses another size also when the DSA turns on no test. |
| Viewport depth range | The range is tz - sz to tz + sz. With the rasterizer bit `clip_halfz`, it is tz to tz + sz. The decoder refuses a reversed range and a range outside 0 to 1. It moves a value within 1e-6 of 0 or 1 to 0 or 1. |
| Depth formats 18, 19, and 21 | These formats make records without a GPU object. A test on such a record is refused. Formats 18 and 21 have no stencil bits, so their stencil test is off. |
| Depth transfers | TRANSFER_PUT and TRANSFER_GET of a depth texture or a depth record are refused. No stream transfers a depth resource. |
| Compare mode | A sampler state with S0 bit 15 is refused for a view of a depth texture. The `GL_EXTENSIONS` list of `configs.txt` holds `GL_EXT_shadow_samplers`, so a guest can ask for this mode. |
| Polygon offset | A draw of triangles with S0 bit 20 of the RASTERIZER and the depth test is refused. The decoder does not give the offset to Direct3D 11. Without the depth test, the offset changes no pixel, so the draw runs. `offset2.stream` is refused at its second draw. |
| View of the depth target | A draw that tests the depth or the stencil cannot sample its depth surface. |
| BLIT of a depth resource | The decoder refuses a BLIT of a depth format. Section "Refusals of BLIT" gives each rule of BLIT. |

A depth and stencil clear selects its parts with word 0 of CLEAR. The clear of a depth record does nothing, because the record has no data.

## Copy scenes

The arguments `copysub`, `copyimg`, `copyrgb`, `copypb`, and `mipmap` of the triangle program draw the scenes of this section. Mesa sends one BLIT for each call of `glCopyTexSubImage2D` and `glCopyTexImage2D`. The decoder runs the BLIT of the first four scenes, and it refuses the `mipmap` scene.

The source of each copy is a 64 x 64 gradient. Source pixel (x, y) has the color ((x + 0.5) / 64, (y + 0.5) / 64, 0.25, 0.75). The destination textures of copysub, copyrgb, and copypb hold 30 60 90 120 before the copy. After the copy, the scene draws the texture texel for texel on the 64 x 64 RGBA target, and the program prints every fourth pixel. The pixels of each `.txt` file equal the pixels of its `_llvmpipe.txt` file.

| Scene | Call | Copy |
| :--- | :--- | :--- |
| copysub | `glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 8, 4, 12, 16, 24, 20)` | The 24 x 20 pixels at (12, 16) of a framebuffer object go to (8, 4) of an RGBA texture. |
| copyimg | `glCopyTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, 20, 10, 32, 16, 0)` | The 32 x 16 pixels at (20, 10) go to a new 32 x 16 texture. The scene draws it at (8, 40). |
| copyrgb | `glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 6, 10, 20, 8, 28, 18)` | The 28 x 18 pixels at (20, 8) go to (6, 10) of an RGB texture of format 134. The program also reads that texture. |
| copypb | `glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 8, 4, 12, 16, 24, 20)` | The box of copysub comes from a 64 x 64 pbuffer surface with alpha, which has format 1. |
| mipmap | `glGenerateMipmap(GL_TEXTURE_2D)` | Mesa makes the gradient texture again with the last level 6. RESOURCE_COPY_REGION copies level 0, and one BLIT makes each level from 1 to 6. |

Mesa keeps a window system buffer upside down. So the BLIT of copypb has the source y 48 and the source height -20, and it reads the rows 47 down to 28. The pbuffer has format 1 (B8G8R8A8), so the copy also swaps the B and R bytes. The pixels of `copypb.txt` equal the pixels of `copysub.txt`.

`TestBlitStreams` replays `copysub.stream`, `copyimg.stream`, `copyrgb.stream`, and `copypb.stream` on WARP and on the hardware device. Each pixel of the target must be equal, with the tolerance 0. Section "X formats" gives the rule of the second read of `copyrgb.stream`. `TestMipmapRefused` replays `mipmap.stream` and expects the refusal of section "Refusals of BLIT".

### Streams recorded again for the copy scenes

The copy scenes changed `record/triangle.c`, `record/guest.sh`, and `record/run.sh`. So each scene was recorded again with the same `caps_v2.bin`. Each earlier `.stream`, `.txt`, and `_llvmpipe.txt` file of this directory stayed equal, byte for byte.

### Pixels of the copy scenes

| Stream | Pixel | Value | What it shows |
| :--- | :--- | :--- | :--- |
| copysub | 2 2 | 30 60 90 120 | A destination texel outside the box |
| copysub | 10 6 | 58 74 64 191 | Destination (10, 6) holds source (14, 18) |
| copysub | 30 22 | 137 137 64 191 | Destination (30, 22) holds source (34, 34), in the second-to-last row of the box |
| copysub | 34 22 | 30 60 90 120 | A destination texel to the right of the box, which ends at column 31 |
| copyimg | 10 42 | 90 50 64 191 | Texel (2, 2) of the new texture holds source (22, 12) |
| copyrgb | 6 10 | 82 34 64 255 | Destination (6, 10) holds source (20, 8), and the alpha is ONE |
| copyrgb | 2 2 | 30 60 90 255 | The fill of the RGB texture, with the alpha ONE |
| copypb | 10 6 | 58 74 64 191 | The pixel of copysub after the flip and the swap |

### Fields of BLIT

Each field below has a line of a stream that holds its value. A line gives the command name and the words after its header, in hex. Words 3 to 11 are the destination box, and words 12 to 20 are the source box. A box is the handle, level, format, x, y, z, width, height, and depth of a resource. `TestBlitRecordedWords` decodes the BLIT of each of the first four scenes.

| Field | Word and bits | Scene | Line of the stream |
| :--- | :--- | :--- | :--- |
| Color mask | Word 0 bits 0 to 3 | copysub | `BLIT 0xf 0x0 0x0 0x2 0x0 0x43 0x8 0x4 0x0 0x18 0x14 0x1 0x3 0x0 0x43 0xc 0x10 0x0 0x18 0x14 0x1` (0xf) |
| Linear filter | Word 0 bit 8 | mipmap | `BLIT 0x10f 0x0 0x0 0x4 0x1 0x43 0x0 0x0 0x0 0x20 0x20 0x1 0x4 0x0 0x43 0x0 0x0 0x0 0x40 0x40 0x1` (0x100) |
| Two zero words | Words 1 and 2 | each scene | 0x0 and 0x0 in each line |
| Destination handle | Word 3 | copyimg | `BLIT 0xf 0x0 0x0 0x4 0x0 0x43 0x0 0x0 0x0 0x20 0x10 0x1 0x2 0x0 0x43 0x14 0xa 0x0 0x20 0x10 0x1` (4, the new texture) |
| Destination level | Word 4 | mipmap | Word 4 of the six BLITs is 1 to 6 |
| Destination format | Word 5 | copyrgb | `BLIT 0xf 0x0 0x0 0x2 0x0 0x86 0x6 0xa 0x0 0x1c 0x12 0x1 0x3 0x0 0x43 0x14 0x8 0x0 0x1c 0x12 0x1` (134) |
| Destination x and y | Words 6 and 7 | copyrgb | The line of copyrgb (6 and 10) |
| Destination z | Word 8 | each scene | 0x0 in each line |
| Destination width and height | Words 9 and 10 | copyimg | The line of copyimg (32 and 16) |
| Destination depth | Word 11 | each scene | 0x1 in each line |
| Source handle | Word 12 | copypb | `BLIT 0xf 0x0 0x0 0x3 0x0 0x43 0x8 0x4 0x0 0x18 0x14 0x1 0x2 0x0 0x1 0xc 0x30 0x0 0x18 0xffffffec 0x1` (2, the pbuffer) |
| Source level | Word 13 | mipmap | Word 13 of the six BLITs is 0 to 5 |
| Source format | Word 14 | copypb | The line of copypb (1) |
| Source x and y | Words 15 and 16 | copysub, copypb | The line of copysub (12 and 16), and the line of copypb (12 and 48) |
| Source z | Word 17 | each scene | 0x0 in each line |
| Source width and height | Words 18 and 19, signed | copypb | The line of copypb (24 and -20) |
| Source depth | Word 20 | each scene | 0x1 in each line |

The pbuffer of copypb is `handle 2 target 2 format 1 bind 0xa size 64x64x1` in `copypb.stream`. The new texture of copyimg is `handle 4 target 2 format 67 bind 0xa size 32x16x1` in `copyimg.stream`.

### X formats

A copy into a texture of format 134 or 2 writes the source alpha into the X byte. The decoder reads that byte as 255 in TRANSFER_GET, and a sampler view of the texture reads the alpha as ONE. In `copyrgb.stream`, the view of the RGB texture is `CREATE SVIEW 0xc 0x2 0x86 0x0 0x0 0xa88`, so Mesa also asks for ONE. `virgl_test_server` returns the stored X byte: 0 where Mesa uploaded the RGB fill, and 191 where the copy wrote. So `TestBlitStreams` compares the R, G, and B bytes of the second read of `copyrgb.stream`, and it requires 255 in each X byte.

### Refusals of BLIT

A copy between two formats of one DXGI format, with a positive source height, uses CopySubresourceRegion. Formats 67 and 134 have one DXGI format, and formats 1 and 2 have another. A negative source height, or a swap between B8G8R8A8 and R8G8B8A8, draws one triangle with built-in shaders. The pixel shader reads each source texel without a filter. A BLIT counts toward the draw limit of its submit, as a draw of zero vertices.

The decoder refuses each other BLIT with a reason, and it copies nothing. `TestBlitRefusals` sends each refusal, and then it sends the BLIT of copysub, which runs. A box with the width 0 or the height 0 copies nothing after the verification.

| Rule | Refusal |
| :--- | :--- |
| Word count | A BLIT has 21 words. |
| Filter | Word 0 bit 8 is refused. The BLITs of `glGenerateMipmap` set it. |
| Mask | Word 0 must be 0xf. A bit outside bits 0 to 3 and bit 8 is refused. |
| Two zero words | Words 1 and 2 must be 0. |
| Level | Words 4 and 13 must be 0. The decoder keeps one level of each texture. |
| Depth format | A box of a depth format, 18 to 21, is refused. |
| Z and depth | Each box has the z 0 and the depth 1. |
| Scale | The two boxes have one width, and the destination height equals the size of the source height. A negative width or a negative destination height is refused. |
| Box outside a resource | Each box must be inside its resource. The rows of a negative source height are y + h to y. |
| Format of a box | The format of each box must equal the format of its resource. |
| One resource | The source and the destination must be two resources. |
| Pairs of formats | A copy keeps the format, or it copies between the formats 1, 2, 67, and 134. A copy from an X format to an A format is refused, because the X byte is not a color. |
| RESOURCE_COPY_REGION | The decoder does not support it. `mipmap.stream` holds one. |
| Mip levels | RESOURCE_CREATE with a last level above 0 is refused, so the replay of `mipmap.stream` stops at resource 4. |

## Vertex scenes

The arguments `vformats`, `constattr`, `ushort2`, `instanced`, `lines`, and `pointcoord` of the triangle program draw the scenes of this section. Each scene draws cells of 16 x 16 pixels on the 64 x 64 RGBA target. Cell (c, r) starts at pixel (16c, 16r), and the program prints every fourth pixel. The pixels of each `.txt` file equal the pixels of its `_llvmpipe.txt` file.

| Scene | Draws | Decoder |
| :--- | :--- | :--- |
| vformats | Cell i reads attribute 1 in form i of section "Formats of vertex attributes". The values are 40 80 120 100. | Refuses CREATE_OBJECT of the first elements object, which has format 61. |
| constattr | Attribute 1 comes from `glVertexAttrib4f` with its array off. Cell (0, 0) gets 0.2 0.4 0.6 0.8, and cell (1, 0) gets 1 0.6 0.2 1. | Draws each cell. |
| ushort2 | Attribute 1 holds 2 unsigned shorts that are not normalized. The color is (x k.x, y k.y, 0, 1). | Draws each cell. |
| instanced | `GL_EXT_instanced_arrays` draws the quad of cell (0, 0), moved by the offset of each instance, with the color of the instance. | Draws each cell. |
| lines | Each draw mode of OpenGL ES 2 except `GL_TRIANGLES`, as section "Draw modes" gives. | Draws each cell. |
| pointcoord | One green point, then two points and a line whose red and green values come from `gl_PointCoord`. | Draws the green point, and refuses the next draw. |

`TestConstattrStream`, `TestUshort2Stream`, `TestInstancedStream`, and `TestLinesStream` replay their streams on WARP and on the hardware device. Each pixel of the target must be equal, with the tolerance 0. The line of two colors in `lines.stream` has the tolerance 1. `TestVformatsStreamRefused` expects the refusal of format 61, and `TestPointcoordStreamRefused` expects the refusal of `gl_PointCoord`.

### Formats of vertex attributes

The table gives the format of element 1 of each elements object of `vformats.stream`, in the order of the cells. The pixel is the first pixel of the cell. A form of 2 components that is not normalized shows the alpha 1, because the shader scales w = 1 by 1/255. `TestVertexFormatsRecorded` reads each format from the stream.

| Cell | GL type | Components | Normalized | Format | Pixel | Decoder |
| ---: | :--- | ---: | :--- | ---: | :--- | :--- |
| 0 | `GL_SHORT` | 2 | No | 61 | 40 80 0 1 | Refuses |
| 1 | `GL_SHORT` | 2 | Yes | 57 | 40 80 0 255 | Refuses |
| 2 | `GL_SHORT` | 4 | No | 63 | 40 80 120 100 | Refuses |
| 3 | `GL_SHORT` | 4 | Yes | 59 | 40 80 120 100 | Refuses |
| 4 | `GL_UNSIGNED_SHORT` | 2 | No | 53 | 40 80 0 1 | Reads `DXGI_FORMAT_R16G16_UINT`, and the shader converts the integers to floats |
| 5 | `GL_UNSIGNED_SHORT` | 2 | Yes | 49 | 40 80 0 255 | Refuses |
| 6 | `GL_UNSIGNED_SHORT` | 4 | No | 55 | 40 80 120 100 | Refuses |
| 7 | `GL_UNSIGNED_SHORT` | 4 | Yes | 51 | 40 80 120 100 | Refuses |
| 8 | `GL_BYTE` | 2 | No | 83 | 40 80 0 1 | Refuses |
| 9 | `GL_BYTE` | 4 | No | 85 | 40 80 120 100 | Refuses |
| 10 | `GL_UNSIGNED_BYTE` | 2 | No | 70 | 40 80 0 1 | Refuses |
| 11 | `GL_UNSIGNED_BYTE` | 4 | No | 72 | 40 80 120 100 | Refuses |
| 12 | `GL_BYTE` | 2 | Yes | 75 | 40 80 0 255 | Refuses |
| 13 | `GL_BYTE` | 4 | Yes | 77 | 40 80 120 100 | Refuses |
| 14 | `GL_UNSIGNED_BYTE` | 2 | Yes | 65 | 40 80 0 255 | Refuses |
| 15 | `GL_UNSIGNED_BYTE` | 4 | Yes | 67 | 40 80 120 100 | Reads `DXGI_FORMAT_R8G8B8A8_UNORM` |

The vertex buffer mask of `Caps("ggfx")` holds only the formats that the decoder draws. But Mesa 25.0.7 sends each form of the table without a conversion, also a form that the mask does not hold.

### Format 53

Format 53 holds 2 unsigned shorts that are not normalized, so the shader gets 3 as 3.0. Direct3D 11 has no scaled vertex format. So the input layout reads `DXGI_FORMAT_R16G16_UINT`, and the WGSL text reads the register as `vec4<u32>` and converts it with `vec4<f32>`. Direct3D 11 fills the missing components of an integer format with the integers 0 and 1, so the shader gets (x, y, 0, 1).

The pipeline key holds the input type of each element. Two draws with one shader pair, one with format 53 and one with a float format, use two pipelines. A normalized format would read 40 as 40 / 65535, and the cell would be black.

### Facts of the vertex streams

`TestVertexScenesRecorded` reads these facts from the streams.

| Fact | Value |
| :--- | :--- |
| Element offset | 0 in each element of the six streams. Mesa puts each attribute in its own vertex buffer, and the buffer offset holds the position in an interleaved array. |
| Constant attribute | `constattr.stream` gives attribute 1 a vertex buffer with the stride 0 and the divisor 0. |
| Divisors | The two elements objects of `instanced.stream` have the divisors 0 1 1 and 0 1 2. |
| Instance counts | The five DRAW_VBO commands of `instanced.stream` have the instance counts 4, 1, 1, 2, and 4. `glDrawArrays` sends 1. A draw of 0 instances sends no DRAW_VBO. |
| Start instance | 0 in each DRAW_VBO. |

### Pixels of the instanced scene

| Row | Call | Cells and colors |
| :--- | :--- | :--- |
| 0 | `glDrawArraysInstancedEXT`, 4 instances, divisor 1 | 255 0 0, 0 255 0, 0 0 255, and 255 255 0 |
| 1 | One instance, then `glDrawArrays` with the divisor 1, then 0 instances | 51 102 153 in cell 0 and 204 153 102 in cell 1. Cells 2 and 3 stay black. |
| 2 | `glDrawElementsInstancedEXT`, 2 instances | 0 255 255 and 255 0 255. Cells 2 and 3 stay black. |
| 3 | 4 instances, divisor 1 for the offset and 2 for the color | 102 0 0 in cells 0 and 1, and 0 102 0 in cells 2 and 3 |

### Instances and divisors

An element with the divisor d above 0 reads one value for each d instances. The input layout gives that element the class `D3D11_INPUT_PER_INSTANCE_DATA` and the step rate d. A draw of more than one instance calls `DrawInstanced` or `DrawIndexedInstanced` with the start instance 0. A draw of 0 or 1 instances calls `Draw` or `DrawIndexed`, as before. A divisor above 65536 becomes 65536, because one draw has at most 65536 instances. The vertices of all instances count toward the limit of the draw and the limit of the submit.

### Cause of the CreateInputLayout failure

A stream with format 53 stopped at `ID3D11Device::CreateInputLayout`, with E_INVALIDARG. The decoder refused CREATE_OBJECT of the elements object with format 53. So BIND_OBJECT of that object failed, and the previous elements object, with fewer elements, stayed bound. The vertex shader then read an IN register without an element, and Direct3D refused the input layout. The decoder now draws format 53. It also refuses a vertex shader that reads IN[r] without element r, with a reason and before Direct3D. `TestDrawRefusedElementsKeepLayout` sends that sequence, and a draw after the refusal runs.

### Refusals of the vertex scenes

The decoder refuses each of these draws with a reason, and it draws nothing. The next draw of the context runs. `TestDrawInstanceRefusals` and `TestDrawRefusedElementsKeepLayout` send a refusal of each rule that has a draw, then a draw that runs. `TestDrawPointSprite` and `TestPointcoordStreamRefused` also refuse a point coordinate.

| Rule | Refusal |
| :--- | :--- |
| Instance count | A count above 65536 is refused. |
| Start instance | A start instance other than 0 is refused. No recording holds one. |
| Vertices of a draw | The count times the instance count must be at most 1048576. |
| Vertices of a submit | The vertices of all instances of all draws of a submit must be at most 16777216. |
| Divisors of one buffer | The elements of one vertex buffer must have one divisor. |
| Input without an element | A vertex shader that reads IN[r] needs an elements object with more than r elements. |
| Other formats | The 14 refused formats of section "Formats of vertex attributes" stay refused at CREATE_OBJECT. |
| Point coordinate | A draw of points with a sprite coordinate word other than 0 is refused. So is a fragment shader with an input of the semantic PCOORD. |
| Other limits | Modes other than points, lines, and triangles, a constant buffer index other than 0, and mip levels stay refused. |

### Streams recorded again for the vertex scenes

The vertex scenes changed `record/triangle.c`, `record/guest.sh`, and `record/run.sh`. So each earlier scene was recorded again with the same `caps_v2.bin`. Each of the 72 earlier `.stream`, `.txt`, and `_llvmpipe.txt` files of this directory stayed equal, byte for byte.

### Draw modes

The field `prim_mask` of set 1 has one bit for each mode that the driver may send in DRAW_VBO. `Caps("ggfx")` sets the bits 0 (points), 1 (lines), and 4 (triangles). The driver converts each other mode to one of these three. The table gives the draws of `lines.stream` in their order. `TestLinesRecorded` reads the mode, the index flag, and the count of each draw from the stream.

| Call | Mode and indexes in DRAW_VBO |
| :--- | :--- |
| `glDrawArrays(GL_LINES)`, 4 draws | 1, no indexes |
| `glDrawArrays(GL_LINE_STRIP)` with 4 vertices | 1, 6 indexes |
| `glDrawArrays(GL_LINE_LOOP)` with 4 vertices | 1, 8 indexes |
| `glDrawElements(GL_LINES)` with 2 indexes | 1, 2 indexes |
| `glDrawElements(GL_LINE_STRIP)` with 3 indexes | 1, 4 indexes |
| `glDrawArrays(GL_POINTS)` with 4 vertices | 0, no indexes |
| `glDrawElements(GL_POINTS)` with 2 indexes | 0, 2 indexes |
| `GL_LINES` and `GL_POINTS` with `glCullFace(GL_FRONT_AND_BACK)` | 1 and 0, no indexes. The cull face removes no line and no point. |
| `glDrawArrays(GL_TRIANGLE_STRIP)` and `glDrawArrays(GL_TRIANGLE_FAN)` with 4 vertices | 4, 6 indexes each |

The mask must have the bits 0 and 1. With a mask of triangles only, the guest program of Android 16 stopped in `libgallium_dri.so` at the first draw of a line. No recording in this folder shows that stop. The largest point size and the largest line width of the capability set are 1. So each point covers one pixel, and each line is one pixel wide. Direct3D 11 draws the pixels of `lines.txt` for its point list and its line list. Each vertex of these draws is at the center of a pixel. No recording proves the pixels of another position.

The rasterizer state of polygons changes no line and no point. So the decoder ignores the cull face, the fill modes, the polygon stipple, and the polygon offset for these two modes. `TestDrawPolygonStateOfLinesAndPoints` draws with each of these states. Only the front stencil face applies to a line and a point, so the decoder also ignores the back face. `TestDrawStencilOfLinesAndPoints` verifies that rule.

The decoder refuses the line stipple, the last pixel of a line, and a line width above 1. It also refuses a point size above 1 that comes from the rasterizer state. It ignores the size that a vertex shader writes to `gl_PointSize`, so each point covers one pixel. That agrees with the largest point size of the capability set, and no recording has a larger size. It draws points and lines without smoothing, also when the smooth bit is 1. `TestDrawLineAndPointRules` verifies these rules. No recording has one of these states, because the driver sets none of them for the scenes of this folder.

The driver sends `gl_PointCoord` as an input of the fragment shader with the semantic PCOORD. It also sets a bit in the sprite coordinate word, which is word 3 with the handle as word 0. In `pointcoord.stream`, the two forms are `CREATE RS 0x6 0x210000c2 0x3f800000 0x0 0xffff 0x3f800000 0x0 0x0 0x0` and `CREATE RS 0xa 0x210000c2 0x3f800000 0x100 0xffff 0x3f800000 0x0 0x0 0x0`. `TestPointcoordRecorded` reads both words.

### Streams recorded again for the lines scene

The new mask changes one byte of each capability reply: byte 288 changes from 0x10 to 0x13. So each scene was recorded again with the new `caps_v2.bin`. Each earlier `.stream` file differs in that byte of its two capability replies only. Each earlier `.txt` file, each `_llvmpipe.txt` file, and `probe.stream` stayed equal, byte for byte.
