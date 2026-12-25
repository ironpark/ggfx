# Protocol reference headers

This directory holds three C header files. They are reference copies of the virgl and vtest protocol headers. Use them to look up protocol numbers and structure layouts. No Go code compiles these files. The directory has no Go file, so the Go tools do not treat it as a package.

## Files

| File | URL | Version | Lines |
| :--- | :--- | :--- | ---: |
| `virgl_protocol.h` | `https://gitlab.freedesktop.org/mesa/mesa/-/raw/mesa-25.2.8/src/virtio/virtio-gpu/virgl_protocol.h` | Mesa `mesa-25.2.8` | 783 |
| `virgl_hw.h` | `https://gitlab.freedesktop.org/mesa/mesa/-/raw/mesa-25.2.8/src/virtio/virtio-gpu/virgl_hw.h` | Mesa `mesa-25.2.8` | 877 |
| `vtest_protocol.h` | `https://gitlab.freedesktop.org/virgl/virglrenderer/-/raw/main/vtest/vtest_protocol.h` | virglrenderer `main`, downloaded 2026-11-25 | 352 |

The `vtest_protocol.h` header names no commit, so its version column gives the download date. The Lines column is the output of `wc -l`.

## License

The three files are licensed under the MIT License. Each file keeps its license notice at the top. The file `NOTICE.md` of the module holds the notice text for Mesa and virglrenderer.

## Date

The files were downloaded on 2026-11-25.

## Maintenance

The files are unchanged copies, and their line endings are LF. Do not edit them. To update a file, download it again, replace it, and update the table in this README.
