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

package virgl

import (
	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// resourceView is the set of resources that one decoder may reach. The decoders of a family share one
// resourceTable, and each decoder reaches a resource only after it created the resource or attached it.
// A handle that is not attached gives the same error as a handle that the table does not hold.
// Every use of a resource handle by a decoder goes through the methods of the view.
//
// Each resource counts its holders, which are the views that have it attached. A resource with no
// holder is removed, so no resource stays that no decoder can reach.
type resourceView struct {
	fam      *family
	attached map[uint32]struct{}
}

// newResourceView returns an empty view for a new decoder of the family. The family keeps the view
// until release.
func newResourceView(f *family) *resourceView {
	v := &resourceView{fam: f, attached: make(map[uint32]struct{})}
	f.views[v] = struct{}{}
	return v
}

// require returns the error for an unknown handle unless the resource is attached to the view.
func (v *resourceView) require(handle uint32) error {
	if _, ok := v.attached[handle]; !ok {
		return errUnknownResource(handle)
	}
	return nil
}

// create adds the resource to the table of the family and attaches it to the view.
func (v *resourceView) create(a vtest.ResourceArgs) error {
	if err := v.fam.table.create(a); err != nil {
		return err
	}
	v.fam.table.items[a.Handle].holders = 1
	v.attached[a.Handle] = struct{}{}
	return nil
}

// attach attaches a resource of the table to the view. It does nothing for a resource that is attached.
func (v *resourceView) attach(handle uint32) error {
	if _, ok := v.attached[handle]; ok {
		return nil
	}
	r, err := v.fam.table.lookup(handle)
	if err != nil {
		return err
	}
	r.holders++
	v.attached[handle] = struct{}{}
	return nil
}

// detach removes a resource from the view. The last detach removes the resource from the table.
func (v *resourceView) detach(handle uint32) error {
	if err := v.require(handle); err != nil {
		return err
	}
	v.drop(handle)
	return nil
}

// drop removes the attachment of handle from the view. The handle must be attached. The last holder
// removes the resource from the table.
func (v *resourceView) drop(handle uint32) {
	delete(v.attached, handle)
	r, ok := v.fam.table.items[handle]
	if !ok {
		return
	}
	r.holders--
	if r.holders <= 0 {
		_ = v.fam.table.unref(handle) // the resource exists, so unref cannot fail
	}
}

// unref removes a resource of the view from the table, and from the view of every decoder of the
// family. A later resource with the same handle is not reachable through an old attachment.
func (v *resourceView) unref(handle uint32) error {
	if err := v.require(handle); err != nil {
		return err
	}
	if err := v.fam.table.unref(handle); err != nil {
		return err
	}
	for other := range v.fam.views {
		delete(other.attached, handle)
	}
	return nil
}

// release detaches every resource of the view and removes the view from the family.
func (v *resourceView) release() {
	for handle := range v.attached {
		v.drop(handle)
	}
	delete(v.fam.views, v)
}

// put writes the bytes of a transfer to a resource of the view.
func (v *resourceView) put(x vtest.Transfer, data []byte) error {
	if err := v.require(x.Handle); err != nil {
		return err
	}
	return v.fam.table.put(x, data)
}

// get returns the bytes of a transfer from a resource of the view.
func (v *resourceView) get(x vtest.Transfer) ([]byte, error) {
	if err := v.require(x.Handle); err != nil {
		return nil, err
	}
	return v.fam.table.get(x)
}

// gpuBuffer returns the GPU buffer of a buffer resource of the view.
func (v *resourceView) gpuBuffer(handle uint32) (gpu3d.Buffer, error) {
	if err := v.require(handle); err != nil {
		return nil, err
	}
	return v.fam.table.gpuBuffer(handle)
}

// bufferData returns the bytes of a buffer resource of the view. The caller must not change them.
func (v *resourceView) bufferData(handle uint32) ([]byte, error) {
	if err := v.require(handle); err != nil {
		return nil, err
	}
	return v.fam.table.bufferData(handle)
}

// colorTexture returns the GPU texture and the record of a color texture resource of the view.
func (v *resourceView) colorTexture(handle uint32) (gpu3d.Texture, *resource, error) {
	if err := v.require(handle); err != nil {
		return nil, nil, err
	}
	return v.fam.table.colorTexture(handle)
}

// depthResource returns the record and the GPU texture of a depth resource of the view. The texture is
// nil for a depth record.
func (v *resourceView) depthResource(handle uint32) (gpu3d.Texture, *resource, error) {
	if err := v.require(handle); err != nil {
		return nil, nil, err
	}
	return v.fam.table.depthResource(handle)
}

// sampledTexture returns the GPU texture and the record of a color texture or a depth texture of the view.
func (v *resourceView) sampledTexture(handle uint32) (gpu3d.Texture, *resource, error) {
	if err := v.require(handle); err != nil {
		return nil, nil, err
	}
	return v.fam.table.sampledTexture(handle)
}
