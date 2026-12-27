// Copyright 2026 The Ebitengine Authors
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

package gl

// UniformLocationCount returns the number of the uniform locations the context holds.
func UniformLocationCount(c Context) int {
	return len(c.(*defaultContext).uniformLocations)
}

// TmpArrayBufferByteLength returns the current byte length of the context's temporary JS ArrayBuffer.
func TmpArrayBufferByteLength(c Context) int {
	return c.(*defaultContext).tmpBuf.byteLength
}

// TrimTmpArrayBuffer calls Trim on c's underlying defaultContext.
func TrimTmpArrayBuffer(c Context) {
	c.(*defaultContext).Trim()
}

// CloseTmpArrayBuffer calls Close on c's underlying defaultContext.
func CloseTmpArrayBuffer(c Context) {
	c.(*defaultContext).Close()
}

// TrackedObjectCount returns the total number of tracked WebGL object IDs across all tables.
func TrackedObjectCount(c Context) int {
	dc := c.(*defaultContext)
	return len(dc.buffers.idToValue) +
		len(dc.framebuffers.idToValue) +
		len(dc.programs.idToValue) +
		len(dc.shaders.idToValue) +
		len(dc.syncs.idToValue) +
		len(dc.textures.idToValue) +
		len(dc.vertexArrays.idToValue)
}
