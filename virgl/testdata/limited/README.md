# Limited recordings

This directory holds Mesa streams that were recorded with the capability set of this server. The set is `Caps("ggfx")` in `virgl/caps.go`. Mesa chooses commands, formats, and shader text from the capabilities that the server reports. The first recording in `virgl/testdata` used the capabilities of `virglrenderer`, which are larger. The decoder must run the streams that Mesa sends to this server.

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

`TestCapsFile` compares `caps_v2.bin` with the code. `TestLimitedRecordings` counts the commands, the objects, and the messages of the three streams, and it checks the capability replies. `TestDrawScene` replays `scene.stream` on each device.

## Command

```text
CAPS=<path of caps_v2.bin> RUNGV=<path to rungv> GVX_CACHE_DIR=<layer cache directory> bash virgl/testdata/record/run.sh <destination directory>
```

The script replaces the body of the reply to GET_CAPS2 with `caps_v2.bin`. It replaces the body of the reply to GET_CAPS with the first 308 bytes of the same file. Copy `clear.stream`, `triangle.stream`, `triangle.txt`, `scene.stream`, `scene.txt`, and `scene_llvmpipe.txt` from the destination directory into this directory. Do not copy `llvmpipe.txt`.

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
