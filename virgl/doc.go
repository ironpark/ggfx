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

// Package virgl decodes the virgl commands that Mesa sends to a server, and draws them with Direct3D 11.
//
// # Use
//
// The package is for a program that draws for a guest. An example is the GPU worker process of gvx
// (https://github.com/gfire-sigs/gvx). The guest runs Mesa with its virgl driver, and the program passes the
// requests of the guest to a [Decoder]. [NewDeviceDecoder] opens the device and returns the decoder of the
// first guest context. [Decoder.NewSibling] returns a decoder for each further context. The package vtest
// serves a decoder over the vtest protocol of Mesa, for test programs.
//
// The device needs Windows. On another system the package builds, but NewDeviceDecoder gives an error.
//
// # Confinement
//
// A guest chooses the commands, the shaders, and the data. The decoder verifies each command, limits the
// memory and the objects of a guest, and translates each shader. But the translated shaders still go through
// the HLSL compiler, and the compiled shaders and the draws go to the GPU driver of the host. A guest can
// attack a defect in them. So a program that serves a guest it does not trust must confine the decoder:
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
package virgl
