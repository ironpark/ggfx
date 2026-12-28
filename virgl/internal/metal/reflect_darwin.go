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

package metal

import (
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// mtlBindingType is MTLBindingType, the kind of a resource that a function reads.
type mtlBindingType uintptr

const (
	mtlBindingTypeBuffer  mtlBindingType = 0
	mtlBindingTypeTexture mtlBindingType = 2
	mtlBindingTypeSampler mtlBindingType = 3
)

// mtlPipelineOptionBindingInfo is MTLPipelineOptionBindingInfo. With it, the device returns the
// resources that the functions of a new pipeline state read.
const mtlPipelineOptionBindingInfo = 1 << 0

var (
	selNewRenderPipelineStateReflection = objc.RegisterName("newRenderPipelineStateWithDescriptor:options:reflection:error:")
	selVertexBindings                   = objc.RegisterName("vertexBindings")
	selFragmentBindings                 = objc.RegisterName("fragmentBindings")
	selType                             = objc.RegisterName("type")
	selIndex                            = objc.RegisterName("index")
	selIsUsed                           = objc.RegisterName("isUsed")
	selBufferDataSize                   = objc.RegisterName("bufferDataSize")
	selTextureType                      = objc.RegisterName("textureType")
)

// mtlBinding is one resource that a function of a pipeline state reads: an MTLBinding. Metal lists only
// the resources that the compiled function still reads.
type mtlBinding struct {
	typ   mtlBindingType
	index int // the number in [[buffer(index)]], [[texture(index)]], or [[sampler(index)]]
	// size is the bytes that the function reads from a buffer: the size of the type of the argument. It
	// is 0 for another resource.
	size int
	// textureType is the type of a texture, mtlTextureType2D for texture2d. It is 0 for another resource.
	textureType mtlTextureType
}

// newRenderPipelineStateWithBindings is newRenderPipelineState, and it also returns the resources that
// the vertex function and the fragment function read. A buffer of a vertex descriptor is no such
// resource. It needs macOS 13.
func (d mtlDevice) newRenderPipelineStateWithBindings(desc *mtlRenderPipelineDescriptor) (state mtlRenderPipelineState, vertex, fragment []mtlBinding, merr *mtlError) {
	withAutoreleasePool(func() {
		rpd := desc.new()
		defer release(rpd)
		// Metal stores the reflection and the NSError autoreleased, so both are read inside the pool.
		var reflection, nsErr objc.ID
		id := objc.ID(msgSend(d.id, selNewRenderPipelineStateReflection, uintptr(rpd), mtlPipelineOptionBindingInfo,
			uintptr(unsafe.Pointer(&reflection)), uintptr(unsafe.Pointer(&nsErr))))
		if id == 0 {
			if merr = nsErrorInfo(nsErr); merr == nil {
				merr = &mtlError{
					domain:  mtlLibraryErrorDomain,
					code:    mtlLibraryErrorInternal,
					message: "the device returned no pipeline state and no error",
				}
			}
			return
		}
		if reflection == 0 || !respondsToSelector(reflection, selVertexBindings) {
			release(id)
			merr = packageError("the device returned no bindings of the pipeline state")
			return
		}
		state = mtlRenderPipelineState{id}
		vertex = bindingsOf(objc.ID(msgSend(reflection, selVertexBindings)))
		fragment = bindingsOf(objc.ID(msgSend(reflection, selFragmentBindings)))
	})
	return state, vertex, fragment, merr
}

// bindingsOf returns the used bindings of an NSArray of MTLBinding.
func bindingsOf(array objc.ID) []mtlBinding {
	var out []mtlBinding
	for i, n := uintptr(0), msgSend(array, selCount); i < n; i++ {
		b := objc.ID(msgSend(array, selObjectAtIndex, i))
		if !msgSendBool(b, selIsUsed) {
			continue
		}
		binding := mtlBinding{typ: mtlBindingType(msgSend(b, selType)), index: int(msgSend(b, selIndex))}
		switch binding.typ {
		case mtlBindingTypeBuffer:
			binding.size = int(msgSend(b, selBufferDataSize))
		case mtlBindingTypeTexture:
			binding.textureType = mtlTextureType(msgSend(b, selTextureType))
		}
		out = append(out, binding)
	}
	return out
}
