# Decoder GPU gate

The decoder GPU gate runs a Mesa client in a Debian guest and draws on the host GPU through `ggfx-vtest`. The guest draws one clear, one triangle, and one scene. The host reads the pixels back and compares them with fixed reference values. Run the gate after you change the decoder, the shader translation, or the Direct3D 11 device.

## What the gate proves

The gate proves these facts. The script stops at the first stage that fails.

- Mesa in the guest selects the virgl renderer of the host. The renderer name holds the adapter name of the host GPU.
- The decoder runs the clear, the triangle, and the scene of Mesa without a GL error.
- The clear writes the color 51, 102, 153, 255 to the framebuffer, with a tolerance of 1.
- The triangle with three colors matches the llvmpipe reference at five pixels, with a tolerance of 2.
- The scene matches the llvmpipe reference at 17 pixels, with a tolerance of 2. The scene covers two quads in one index buffer, uniform changes, a scissor, a blend, and a buffer update. Its sample pixels avoid the diagonals of its blended quad.
- The server log holds no connection error.

## What the gate does not prove

The gate runs one clear, one triangle, and one scene. It does not cover depth or textures. A later version of the gate needs these conditions:

- The HLSL compiler runs in its own process.
- The decoder refuses shader loops.
- The decoder recovers after a device reset.

## Requirements

The host needs a Windows session with a Direct3D 11 GPU driver, a network, and a Go toolchain. The guest downloads its packages from the Debian mirror on every run.

| Requirement | Reason |
| :--- | :--- |
| Windows with a Direct3D 11 driver | The server draws on the host GPU. |
| A `rungv` program | The script starts the guest with it. Set its path in `RUNGV`. |
| A network | The guest downloads packages, and it reaches the server at `10.0.2.2`. |
| A free loopback port, 7200 by default | The server listens on `127.0.0.1` at this port. |
| Git Bash and a Go toolchain | The script runs under Bash and builds `ggfx-vtest` and `comparepix`. |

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
4. Run `bash cmd/ggfx-vtest/gate/run.sh`.
5. Read the last line of the output. The line `DECODER-GATE-OK` means success.
6. After a failure, read the logs that the script prints. Then remove the work directory.

## Script stages

The script runs these stages in order. A failed stage stops the run.

- Build `ggfx-vtest` and `comparepix` in the work directory.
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

- A `CONSTANT` input is refused. Direct3D 11 and Mesa pick different vertices for it (`virgl/tgsi/link.go`).
- Flat shading of a `COLOR` input is refused (`virgl/draw.go`).
- The viewport depth range comes from the scale and the translate of z. A reversed range or a range outside 0 to 1 is refused. The depth change applies only when the rasterizer state lacks `CLIP_HALFZ` (`virgl/draw.go`).
- A depth or stencil state that Direct3D 11 cannot run is refused. An example is a depth surface of another size. For triangles, other examples are two stencil faces with different references or masks, and a polygon offset with the depth test (`virgl/depth.go`).
- A shader samples a texture only with `TEX` and `TXB` on a 2D target. The translation refuses other texture opcodes and targets (`virgl/tgsi/wgsl_texture.go`).
- Pixels on a triangle edge can differ from Mesa, because the decoder rasterizes with Direct3D 11. The gate samples interior pixels only.
- The decoder also refuses the alpha test, clip planes, logic ops, a sample mask with a lowest bit of 0, and 1-byte indexes (`virgl/draw.go`).
- For triangles, the decoder refuses the polygon stipple and fill modes other than fill (`virgl/draw.go`).
- For lines, the decoder refuses the stipple, the last pixel, and a width above 1. For points, it refuses `gl_PointCoord` and a size above 1 in the rasterizer state. It ignores `gl_PointSize`, so each point covers one pixel. It draws both without smoothing (`virgl/draw.go`).
