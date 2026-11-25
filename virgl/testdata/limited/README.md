# Limited recordings

This directory holds Mesa streams that were recorded with the capability set of this server. The set is `Caps("ggfx")` in `virgl/caps.go`. Mesa chooses commands, formats, and shader text from the capabilities that the server reports. The first recording in `virgl/testdata` used the capabilities of `virglrenderer`, which are larger. The decoder must run the streams that Mesa sends to this server.

## Files

| File | Content |
| :--- | :--- |
| `caps_v2.bin` | Set 2 of `Caps("ggfx")`, 1384 bytes. The recorder sends it as the reply to GET_CAPS2. |
| `clear.stream` | Stream of a run that clears the framebuffer and draws no triangle. |
| `triangle.stream` | Stream of a run that clears the framebuffer and draws one triangle. |
| `triangle.txt` | Output of the triangle program over the recorder. |

`TestCapsFile` compares `caps_v2.bin` with the code. `TestLimitedRecordings` counts the commands of both streams and checks the capability replies.

## Command

```text
CAPS=<path of caps_v2.bin> RUNGV=<path to rungv> GVX_CACHE_DIR=<layer cache directory> bash virgl/testdata/record/run.sh <destination directory>
```

The script replaces the body of the reply to GET_CAPS2 with `caps_v2.bin`. It replaces the body of the reply to GET_CAPS with the first 308 bytes of the same file. Copy `clear.stream`, `triangle.stream`, and `triangle.txt` from the destination directory into this directory. Do not copy `llvmpipe.txt`.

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
