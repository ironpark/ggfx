# Recorded virgl streams

This directory holds streams that Mesa sent to a virgl server. The tests of `proto` and `internal/tgsi` read them. A Debian guest recorded them. The `.stream` files are binary.

## Files

| File | Content |
| :--- | :--- |
| `clear.stream` | Stream of a run that clears the framebuffer and draws no triangle. |
| `triangle.stream` | Stream of a run that clears the framebuffer and draws one triangle. |
| `shaders/` | The shader texts of `clear.stream` and `triangle.stream`. |
| `limited/clear.stream`, `limited/triangle.stream` | The same two runs with the smaller capability set of the decoder. |
| `limited/texture.stream` | Stream of a run that draws a scene with textures. |
| `limited/probe.stream` | Stream of a run that changes one field of a sampler or of a sampler view in each step. |

## Record format

Each record has three parts:

1. One byte of direction. The value 0 marks a client message. The value 1 marks a server reply.
2. A four-byte little-endian length.
3. The bytes.

A client record holds the 8-byte header (the length word, then the ID word) and the body. A server record holds the bytes that the server sent to the client. The recorder does not record a message with ID 10 (`PING_PROTOCOL_VERSION`). `clear.stream` and `triangle.stream` use no replacement capabilities, so every reply comes from the real `virgl_test_server`. The streams in `limited/`, except `probe.stream`, hold the capability set of the decoder in the replies to GET_CAPS and GET_CAPS2.

## Versions

| Component | Version |
| :--- | :--- |
| Debian image | `debian:trixie` |
| Mesa (`libgl1-mesa-dri`, `mesa-libgallium`) | 25.0.7-2+deb13u1 |
| virgl-server (`virgl_test_server`) | 1.1.0-2 |
| virglrenderer (`libvirglrenderer1`) | 1.1.0-2 |
| LLVM (`libllvm19`) | 1:19.1.7-3+b1 |
| gcc | 4:14.2.0-1 |

The command and object names come from `virgl/ref/virgl_protocol.h`. That header is from Mesa 25.2.8, which is newer than the Mesa 25.0.7 of the guest.

## Commands in each stream

The table counts each command number. The names come from `virgl_protocol.h`.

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
| 32 | SET_TESS_STATE | 0 | 1 |
| 33 | SET_MIN_SAMPLES | 0 | 1 |
| 38 | SET_FRAMEBUFFER_STATE_NO_ATTACH | 1 | 1 |
| 52 | LINK_SHADER | 0 | 1 |
| | Total | 8 | 26 |

## Objects created

The table counts each object type in the `CREATE_OBJECT` commands.

| Number | Object type | clear.stream | triangle.stream |
| ---: | :--- | ---: | ---: |
| 1 | BLEND | 0 | 1 |
| 2 | RASTERIZER | 0 | 1 |
| 3 | DSA | 0 | 1 |
| 4 | SHADER | 2 | 2 |
| 5 | VERTEX_ELEMENTS | 0 | 1 |
| 8 | SURFACE | 1 | 1 |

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

The server replies have these sizes in both streams. Each size counts the bytes of the record, which include the header when the reply has one.

- GET_CAPS: 316 bytes, which are an 8-byte header and 308 body bytes.
- GET_CAPS2: 1392 bytes, which are an 8-byte header and 1384 body bytes. The length word of the header is 1385.
- TRANSFER_GET: 4 bytes for each of the 5 replies.
- RESOURCE_BUSY_WAIT: 12 bytes for each of the 11 replies.

## Shaders of triangle.stream

| Handle | Stage | Tokens | Length word | Text bytes |
| ---: | :--- | ---: | :--- | ---: |
| 2 | vertex | 32 | 0x103 | 258 |
| 3 | fragment | 25 | 0xe0 | 223 |

The length word counts the text and its zero byte. The text is shown as it stands in the stream.

### Vertex shader, handle 2

```text
VERT
DCL IN[0]
DCL IN[1]
DCL OUT[0], POSITION
DCL OUT[1].xyz, GENERIC[0]
IMM[0] UINT32 {0, 1065353216, 0, 0}
DCL TEMP[0..3]
  0: MOV OUT[1].xyz, IN[1].xyzx
  1: MOV OUT[0].xy, IN[0].xyxx
  2: MOV OUT[0].z, IMM[0].xxxx
  3: MOV OUT[0].w, IMM[0].yyyy
  4: END
```

### Fragment shader, handle 3

```text
FRAG
PROPERTY FS_COLOR0_WRITES_ALL_CBUFS 1
DCL IN[0].xyz, GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
IMM[0] UINT32 {1065353216, 0, 0, 0}
DCL TEMP[0..3]
  0: MOV OUT[0].xyz, IN[0].xyzx
  1: MOV OUT[0].w, IMM[0].xxxx
  2: END
```
