# Decoder GPU gate

The decoder GPU gate runs a Mesa client in a Debian guest and draws on the host GPU through `virgl-vtest`. The guest draws one clear, one triangle, and one scene. The host reads the pixels back and compares them with fixed reference values. Run the gate after you change the decoder, the shader translation, or the Direct3D 11 device.

## What the gate proves

The gate proves these facts. The script stops at the first stage that fails.

- Mesa in the guest selects the virgl renderer of the host. The renderer name holds the adapter name of the host GPU.
- The decoder runs the clear, the triangle, and the scene of Mesa without a GL error.
- The clear writes the color 51, 102, 153, 255 to the framebuffer, with a tolerance of 1.
- The triangle with three colors matches the llvmpipe reference at five pixels, with a tolerance of 2.
- The scene matches the llvmpipe reference at 17 pixels, with a tolerance of 2. The scene covers two quads in one index buffer, uniform changes, a scissor, a blend, and a buffer update. Its sample pixels avoid the diagonals of its blended quad.
- The server log holds no connection error.

## What the gate does not prove

The gate runs one clear, one triangle, and one scene. It does not cover these parts:

- Textures, depth and stencil, copies, and loops in shaders. The tests of `virgl` replay recorded streams for them.
- A shader compiler in a process of its own. The server does not set the option `Compile`, so the compiler runs in the server.
- The loss of the GPU device. The server does not call `Decoder.DeviceLost`.

## Requirements

The host needs a Windows session with a Direct3D 11 GPU driver, a network, and a Go toolchain. The guest downloads its packages from the Debian mirror on every run.

| Requirement | Reason |
| :--- | :--- |
| Windows with a Direct3D 11 driver | The server draws on the host GPU. |
| A `rungv` program | The script starts the guest with it. Set its path in `RUNGV`. |
| A network | The guest downloads packages, and it reaches the server at `10.0.2.2`. |
| A free loopback port, 7200 by default | The server listens on `127.0.0.1` at this port. |
| Git Bash and a Go toolchain | The script runs under Bash and builds `virgl-vtest` and `comparepix`. |

## macOS

`virgl-vtest` also runs on macOS 14 and later, where each connection draws on a Metal device. The gate script itself is a Windows script, so start the server by hand there: `go run ./cmd/virgl-vtest` in `virgl`. macOS has no software adapter, so the flag `-warp` and the variable `GGFX_GATE_WARP` are for Windows only, and the server ends with an error for `-warp`. The limits of the Metal device are in the package comment of `virgl`. The tests of `virgl` replay the recorded streams on the Metal device.

## Linux

`virgl-vtest` also runs on 64-bit Linux (`linux/amd64` and `linux/arm64`), where each connection draws on a Vulkan 1.3 device. The gate script itself is a Windows script, so start the server by hand there: `go run ./cmd/virgl-vtest` in `virgl`. The flag `-warp` and the variable `GGFX_GATE_WARP` are for Windows only, and the server ends with an error for `-warp`.

The server draws on the GPU of the host by default. A host without a GPU gives an error: the server does not go to a software device by itself. Set `GGFX_VIRGL_VULKAN=cpu` to select the software device of the Vulkan driver, as lavapipe of Mesa is. The Vulkan driver compiles the SPIR-V of each guest shader in the process of the server, so a compiler crash ends the server.

The server loads `libvulkan.so.1` at run time and needs glibc, also when it is built with `CGO_ENABLED=0`. The limits of the Vulkan device are in the package comment of `virgl`. The tests of `virgl` replay the recorded streams on the Vulkan device.

## Variables

The gate reads four variables. Only `RUNGV` is required.

| Variable | Default | Effect |
| :--- | :--- | :--- |
| `RUNGV` | Not set | Path of the `rungv` program. The script stops when it is not set. |
| `GVX_CACHE_DIR` | Not set | Passes `-cache-dir` to `rungv`. The directory holds the image layers. |
| `GGFX_GATE_PORT` | `7200` | Loopback port of the server. The guest uses the same port. |
| `GGFX_GATE_WARP` | Not set | Set it to `1` to start the server with `-warp`, the software adapter. |

## Run the gate

The script prints the path of its work directory first. The script stops the guest and the server by their process IDs when it ends. A successful run removes the work directory. After a failure, the script prints the last 30 lines of the server log and of the guest log, and the path of the work directory.

> [!CAUTION]
> The server sends guest shaders to the host GPU driver without confinement. Run only this test program.

1. Open a shell at the root of the repository.
2. Set `RUNGV` to the path of a `rungv` program.
3. Optional: set `GVX_CACHE_DIR` to the image cache directory.
4. Run `bash virgl/cmd/virgl-vtest/gate/run.sh`.
5. Read the last line of the output. The line `DECODER-GATE-OK` means success.
6. After a failure, read the logs that the script prints. Then remove the work directory.

## Script stages

The script runs these stages in order. A failed stage stops the run.

- Build `virgl-vtest` and `comparepix` in the work directory.
- Start the server on `127.0.0.1`. Wait up to 30 seconds for its adapter line.
- Start the guest with `rungv`, with a limit of 600 seconds when `timeout` exists. The guest installs its packages, starts socat, and runs the clear, the triangle, and the scene.
- Verify that the guest ended with `GUEST-OK`. Then stop the server.
- Verify that the three output files hold the renderer line of the adapter and `glError 0`.
- Compare the clear with the constant color, with a tolerance of 1.
- Compare the triangle with `virgl/testdata/llvmpipe.txt`, with a tolerance of 2.
- Compare the scene with `virgl/testdata/limited/scene_llvmpipe.txt`, with a tolerance of 2.
- Verify that the server log holds no connection error.

## Known limits of the decoder

The decoder refuses or changes the states below. Each limit comes from the code. The file names show where the code sets the limit.

- A texture has one level. The decoder refuses a texture with mipmap levels, so `glGenerateMipmap` does not work (`virgl/resource.go`).
- Cube maps and 3D textures are refused (`virgl/resource.go`). The capability set gives them the size 1, so Mesa answers a larger one with `GL_INVALID_VALUE` (`virgl/caps.go`).
- A draw with a blend factor of the constant color or the constant alpha is refused (`virgl/internal/d3d11/device3d_draw_windows.go`).
- A vertex attribute has 1 to 4 floats, 4 normalized unsigned bytes, or 2 unsigned shorts that are not normalized. The decoder refuses each other format. Mesa converts `GL_FIXED` to floats (`virgl/vertex.go`).
- The stride of a vertex buffer, its offset, and the offset of each attribute are multiples of 4. The decoder refuses each other value, because Direct3D 11 leaves such a read undefined (`virgl/internal/gpu3d/gpu3d.go`).
- The decoder refuses an indexed draw when an index plus the index bias is below 0 (`virgl/index.go`).
- A vertex shader has at most 4095 uniform vectors, because the decoder adds one vector of its own. The capability set gives this number, but Mesa reports 4096 (`virgl/internal/tgsi/wgsl.go`).
- A draw needs a color surface. A framebuffer that has only a depth or stencil surface accepts a clear and refuses a draw (`virgl/draw.go`).
- A shader has at most 512 instructions of TGSI. The number bounds the time of the HLSL compiler for a shader without loops. On a Ryzen 7 3700X, about 500 `MAD` instructions took 1.3 seconds of processor time, and about 1000 took 3.2 seconds. The largest of 168 shaders captured from an Android 16 guest has 138 instructions. The number does not bound the time for a shader with loops. A shader with 12 nested loops in 43 instructions took 28 seconds, and one loop with 160 `CONT` took 35 seconds. So a program that serves a guest needs a time limit and a memory limit for the compiler (`virgl/internal/tgsi/parse.go`).
- Branches and loops nest at most 32 deep (`virgl/internal/tgsi/flow.go`).
- A `CONSTANT` input is refused. Direct3D 11 and Mesa pick different vertices for it. Mesa sends such an input, for example, for a varying that the vertex shader copies from a uniform (`virgl/internal/tgsi/link.go`).
- The semantic `FACE` is refused, so `gl_FrontFacing` does not work (`virgl/internal/tgsi/link.go`).
- A shader with the word `invariant` is refused (`virgl/internal/tgsi/parse.go`).
- An index that is not constant works for an array of uniforms. It does not work for a local array of a shader (`virgl/internal/tgsi/parse.go`).
- Flat shading of a `COLOR` input is refused (`virgl/draw.go`).
- The viewport depth range comes from the scale and the translate of z. A reversed range or a range outside 0 to 1 is refused. The depth change applies only when the rasterizer state lacks `CLIP_HALFZ` (`virgl/draw.go`).
- A depth or stencil state that Direct3D 11 cannot run is refused. An example is a depth surface of another size. For triangles, other examples are two stencil faces with different references or masks, and a polygon offset with the depth test (`virgl/depth.go`).
- A shader samples a texture only with `TEX` and `TXB` on a 2D target. The translation refuses other texture opcodes and targets, so `texture2DProj` and `texture2DLod` do not work (`virgl/internal/tgsi/parse.go`, `virgl/internal/tgsi/wgsl_texture.go`).
- Pixels on a triangle edge can differ from Mesa, because the decoder rasterizes with Direct3D 11. The gate samples interior pixels only.
- The decoder also refuses the alpha test, clip planes, logic ops, a sample mask with a lowest bit of 0, and 1-byte indexes (`virgl/draw.go`). Mesa converts `GL_UNSIGNED_BYTE` indexes to 2-byte indexes, so they work.
- For triangles, the decoder refuses the polygon stipple and fill modes other than fill (`virgl/draw.go`).
- For lines, the decoder refuses the stipple, the last pixel, and a width above 1. For points, it refuses `gl_PointCoord` and a size above 1 in the rasterizer state. It ignores `gl_PointSize`, so each point covers one pixel. It draws both without smoothing (`virgl/draw.go`).
- Direct `Put` and `Get` transfers on depth textures (`S8_UINT_Z24_UNORM`) are refused; depth textures can be cleared, rendered into, and sampled (`virgl/resource.go`).
- A single transfer is limited to 64 MiB (`virgl/vtest/server.go`, `virgl/internal/d3d11/device3d_resource_windows.go`), even though textures up to 8192×8192 (256 MiB) can be created.
- One `Submit` accepts at most 65,536 draws and clears, 2^24 vertices, 128 new translated shader pairs, and 512 new pipelines (`virgl/draw.go`, `virgl/pairs.go`).
