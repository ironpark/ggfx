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

// Package virgl decodes the virgl commands that Mesa sends to a server, and draws them with Direct3D 11 on
// Windows, with Metal on macOS, and with Vulkan 1.3 on 64-bit Linux.
//
// # Use
//
// The package is for a program that draws for a guest. An example is the GPU worker process of gvx
// (https://github.com/gfire-sigs/gvx). The guest runs Mesa with its virgl driver, and the program passes the
// requests of the guest to a [Decoder]. [NewDeviceDecoder] opens the device and returns the decoder of the
// first guest context. [Decoder.NewSibling] returns a decoder for each further context. The package vtest
// serves a decoder over the vtest protocol of Mesa, for test programs.
//
// The device is Direct3D 11 on Windows, Metal on macOS (macOS 14 and later), and Vulkan 1.3 on 64-bit
// Linux (linux/amd64 and linux/arm64). On another system, 32-bit Linux included, the package builds, but
// NewDeviceDecoder gives an error that wraps errors.ErrUnsupported.
//
// # Confinement
//
// A guest chooses the commands, the shaders, and the data. The decoder verifies each command, limits the
// memory and the objects of a guest, and translates each shader. But the translated shaders still go through
// the shader compiler of the system, and the compiled shaders and the draws go to the GPU driver of the
// host. A guest can attack a defect in them. So a program that serves a guest it does not trust must confine
// the decoder. On Windows, where the compiler is the HLSL compiler:
//
//   - Run the decoder in a process of its own, with a restricted token and only the handles that it needs.
//   - Set the option Compile, and run the compiler in one more process, with fewer rights, a time limit, and
//     a memory limit. That process calls [CompileStage]. Without the option, the compiler runs in the
//     process of the decoder.
//   - End the process when a method panics or [Decoder.DeviceLost] returns an error. A program that opens a
//     new device after each loss lets a guest reset the GPU of the host again and again.
//
// The package does none of these steps itself.
//
// # Confinement on macOS
//
// The threat model of macOS differs, and the option Compile does not exist there. Metal compiles the MSL
// text of a shader in the system service MTLCompilerService, a process that the device reaches over XPC.
// The service isolates a crash only: a compiler that crashes ends the service and not the decoder. It
// sets no limit on the time or on the memory of a compile. It also does not cover the link of a pipeline
// state, which runs for the process of the decoder and can hang there. The package cannot end such a
// call. So a program that serves a guest it does not trust must run the decoder in a process of its own,
// under a supervisor process that takes these steps:
//
//   - A watchdog: end the decoder process when one of its calls takes longer than a time limit.
//   - A limit on the memory of the decoder process, and a limit on the number of its restarts. Without the
//     second limit, a guest makes the host compile and link again and again.
//   - A sandbox for the decoder process, and a check that the XPC service of the compiler runs under the
//     sandbox that the program expects.
//   - As on Windows, end the process when a method panics or [Decoder.DeviceLost] returns an error.
//
// The package does none of these steps itself.
//
// # Confinement on Linux
//
// The threat model of Linux differs from both, and the option Compile does not exist there. The decoder
// gives each shader to the Vulkan driver as SPIR-V, and the driver compiles it in the process that calls
// it. So the compiler of the driver runs in the process of the decoder, with the rights and the memory of
// that process. No service of the system stands between a shader of a guest and the decoder, as on macOS,
// and the package cannot move the compile to a process with fewer rights, as the option Compile does on
// Windows. A compiler that crashes ends the decoder. A compile or a link of a pipeline that hangs holds
// the decoder, and the package cannot end such a call. The software device goes one step further: the
// driver also runs the compiled shaders of the guest on the processor, in the process of the decoder. So
// a program that serves a guest it does not trust must run the decoder in a process of its own, under a
// supervisor process that takes these steps:
//
//   - A sandbox for the decoder process: a seccomp filter with only the system calls that the decoder and
//     the driver need, namespaces that show the process only the files, the devices, and the network that
//     it needs, and a cgroup that limits its memory, its processor time, and its number of tasks.
//   - A watchdog outside the sandbox: end the decoder process when one of its calls takes longer than a
//     time limit.
//   - A limit on the memory of the decoder process, and a limit on the number of its restarts. Without the
//     second limit, a guest makes the host compile and link again and again.
//   - As on Windows, end the process when a method panics or [Decoder.DeviceLost] returns an error.
//
// The package does none of these steps itself.
//
// # Limits
//
// [Caps] returns the capability set, from which Mesa derives OpenGL ES 2.0. The decoder does not cover all of
// OpenGL ES 2.0. The commands of a guest that uses one of these parts give an error:
//
//   - Textures with mipmap levels, and so glGenerateMipmap.
//   - Cube maps. The set gives them the size 1, the smallest size that Mesa keeps. So Mesa itself answers a
//     larger cube map with GL_INVALID_VALUE.
//   - These parts of a shader: gl_FrontFacing, gl_PointCoord, the qualifier invariant, texture2DProj,
//     texture2DLod, and a local array with an index that is not constant.
//   - A shader with more than 512 instructions of TGSI, or with branches and loops nested deeper than 32. The
//     number 512 bounds the time of the HLSL compiler for a shader without loops. Loops can take much longer.
//   - Some varyings with one value for all vertices, for example a copy of a uniform. Mesa sends them with
//     flat interpolation.
//   - A vertex shader with 4096 uniform vectors, the number that Mesa reports. The decoder accepts 4095,
//     because it adds one vector of its own.
//   - A draw into a depth or stencil surface without a color surface.
//   - Most formats of vertex attributes. The decoder reads floats, 4 normalized unsigned bytes, and 2 unsigned
//     shorts that are not normalized. Mesa converts GL_FIXED to floats.
//   - A stride or an offset of vertex attributes that is not a multiple of 4. Direct3D 11 leaves such a read
//     undefined.
//   - An indexed draw where an index plus the index bias is below 0, which Direct3D 11 leaves undefined too.
//   - The blend factors with the constant color or the constant alpha.
//   - Two stencil faces with different references or masks.
//   - A polygon offset together with the depth test.
//   - A depth range whose near value is larger than its far value.
//   - Direct Put or Get transfers on depth textures (S8_UINT_Z24_UNORM); depth textures can be cleared,
//     rendered into, and sampled, but not uploaded or read back directly.
//   - A single transfer larger than 64 MiB (although textures up to 8192x8192 / 256 MiB can be created).
//   - A single Submit with more than 65,536 draws and clears, 2^24 vertices, 128 new translated shader pairs,
//     or 512 new pipelines.
//
// The file cmd/virgl-vtest/gate/README.md describes each limit and names its place in the code.
//
// # Limits of the Metal device
//
// The Metal device of macOS differs from the Direct3D 11 device in these parts:
//
//   - The options WARP and Compile. macOS has no software adapter, and Metal compiles its shaders itself.
//     NewDeviceDecoder with WARP set, or with a Compile function, gives an error that wraps
//     errors.ErrUnsupported. [CompileStage] compiles HLSL and is for Windows only: on macOS its error wraps
//     errors.ErrUnsupported too.
//   - The border color of a sampler with the wrap clamp to border. Metal has three colors: (0, 0, 0, 0),
//     (0, 0, 0, 1), and (1, 1, 1, 1). A draw with another border color gives an error. A guest reaches this
//     limit with GL_EXT_texture_border_clamp or GL_OES_texture_border_clamp, which the capability set gives.
//     A sampler without that wrap in s and t has no use for its border color, and each color is accepted.
//   - The LOD bias of a sampler. A texture has one level, so a bias changes only the choice between the min
//     filter and the mag filter. With two equal filters the bias has no effect. With two different filters
//     a bias other than 0 gives an error.
//   - A draw that reads a vertex or an instance past the end of a vertex buffer, for example an indexed
//     draw with an index that names such a vertex. Direct3D 11 reads 0 there. Metal does not promise a
//     value, so the decoder reads the indexes of the draw and refuses it.
//
// # Limits of the Vulkan device
//
// The Vulkan device of Linux is for linux/amd64 and linux/arm64. It needs the Vulkan loader
// libvulkan.so.1 and a driver with Vulkan 1.3 and with the features, the extensions, and the limits that
// the device uses. On a host without them, the error of NewDeviceDecoder wraps errors.ErrUnsupported. The
// device differs from the Direct3D 11 device in these parts:
//
//   - The options WARP and Compile. WARP is the software adapter of Windows, and the Vulkan driver
//     compiles its shaders itself. NewDeviceDecoder with WARP set, or with a Compile function, gives an
//     error that wraps errors.ErrUnsupported, before it loads Vulkan. [CompileStage] compiles HLSL and is
//     for Windows only: on Linux its error wraps errors.ErrUnsupported too.
//   - The choice of the adapter. The default is a hardware GPU. On a host without one, NewDeviceDecoder
//     gives an error. It does not go to a software device by itself, because that device compiles and runs
//     the shaders of a guest on the processor, which changes the threat model. Only the variable
//     GGFX_VIRGL_VULKAN=cpu of the environment selects the software device of a Vulkan driver, as
//     lavapipe of Mesa is.
//   - The border color of a sampler with the wrap clamp to border. As Metal, the device has three colors:
//     (0, 0, 0, 0), (0, 0, 0, 1), and (1, 1, 1, 1). A draw with another border color gives an error. A
//     sampler without that wrap in s and t has no use for its border color, and each color is accepted.
//   - The viewport. A draw gives an error when its viewport is larger than the limit
//     maxViewportDimensions of the adapter, or when an edge of the viewport is outside the limit
//     viewportBoundsRange of the adapter.
//   - A draw that reads a vertex or an instance past the end of a vertex buffer, for example an indexed
//     draw with an index that names such a vertex. As for Metal, the decoder reads the indexes of the
//     draw and refuses it.
//   - The link of the program. The device calls Vulkan without cgo, through a dynamic loader in Go. For
//     that loader, a program for linux/amd64 or linux/arm64 that imports this package is linked
//     dynamically, also with CGO_ENABLED=0: it names the interpreter of glibc (ld-linux-x86-64.so.2 or
//     ld-linux-aarch64.so.1) and needs glibc at run time. Such a program is not a static binary any
//     more, and it does not start on a system with musl and without glibc, as Alpine Linux is. The
//     package does not support a static binary or musl on these two targets.
package virgl
