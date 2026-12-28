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
	"bytes"
	"fmt"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
)

// newAttachFamily returns a root and a sibling on a draw device. The root creates the texture 1, the
// vertex buffer 2, and the index buffer 3 of the draw fixture. The sibling has none of them attached.
func newAttachFamily(t *testing.T) (root, sib *Decoder, dev *drawDevice) {
	t.Helper()
	dev = newDrawDevice()
	root = newDecoder(dev)
	t.Cleanup(root.Close)
	sib = mustSibling(t, root)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	mustCreateResource(t, root, bufArgs(3, 12))
	putBytes(t, root, bufBox(3, 0, 12), bytes.Repeat([]byte{1}, 12)) // indexes of 257
	return root, sib, dev
}

// TestAttachIsolation verifies that a decoder reaches only the resources attached to it.
// The resource of another decoder is an unknown handle before Attach and after Detach.
// This holds in a surface, a vertex buffer, an index buffer, Put, and Get.
func TestAttachIsolation(t *testing.T) {
	paths := []struct {
		name    string
		handle  uint32                 // the resource that the path reaches
		before  []uint32               // resources that the path needs besides handle, attached first
		prepare []uint32               // commands that bind the state of the path
		try     func(d *Decoder) error // the use of the resource
	}{
		{"surface", 1, nil, nil, func(d *Decoder) error { return d.Submit(clearCmd(4, [4]float32{1, 0, 0, 1})) }},
		{"draw target", 1, []uint32{2}, nil, func(d *Decoder) error { return d.Submit(plainDraw(3)) }},
		{"vertex buffer", 2, []uint32{1}, nil, func(d *Decoder) error { return d.Submit(plainDraw(3)) }},
		{"index buffer", 3, []uint32{1, 2}, setIndexBufferCmd(3, 2, 0), func(d *Decoder) error { return d.Submit(indexedDraw(6, -1)) }},
		{"put", 2, nil, nil, func(d *Decoder) error { return d.Put(bufBox(2, 0, 4), []byte{1, 2, 3, 4}) }},
		{"get", 2, nil, nil, func(d *Decoder) error { _, err := d.Get(bufBox(2, 0, 4)); return err }},
		{"texture put", 1, nil, nil, func(d *Decoder) error { return d.Put(onePixel(1), []byte{1, 2, 3, 4}) }},
		{"texture get", 1, nil, nil, func(d *Decoder) error { _, err := d.Get(onePixel(1)); return err }},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			root, sib, _ := newAttachFamily(t)
			for _, g := range drawGroups() {
				mustSubmit(t, sib, g.words)
			}
			if p.prepare != nil {
				mustSubmit(t, sib, p.prepare)
			}
			for _, h := range p.before {
				if err := sib.Attach(h); err != nil {
					t.Fatalf("attach %d: %v", h, err)
				}
			}
			wantUnknown := func(when string) {
				t.Helper()
				err := p.try(sib)
				if err == nil {
					t.Fatalf("%s: the use of resource %d gave no error", when, p.handle)
				}
				wantErr(t, err, fmt.Sprintf("resource %d: unknown handle", p.handle))
			}
			wantUnknown("before Attach")
			if err := sib.Attach(p.handle); err != nil {
				t.Fatalf("attach %d: %v", p.handle, err)
			}
			if err := p.try(sib); err != nil {
				t.Fatalf("after Attach: %v", err)
			}
			if err := sib.Detach(p.handle); err != nil {
				t.Fatalf("detach %d: %v", p.handle, err)
			}
			wantUnknown("after Detach")
			if _, err := root.Get(onePixel(1)); err != nil {
				t.Fatalf("the root lost its resource: %v", err)
			}
		})
	}
}

// TestAttachErrors verifies Attach and Detach on an unknown handle, a repeated call, and a closed decoder.
func TestAttachErrors(t *testing.T) {
	_, sib, _ := newAttachFamily(t)
	wantErr(t, sib.Attach(99), "resource 99: unknown handle")
	wantErr(t, sib.Attach(0), "resource 0: unknown handle")
	wantErr(t, sib.Detach(1), "resource 1: unknown handle")

	if err := sib.Attach(1); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := sib.Attach(1); err != nil {
		t.Fatalf("second attach: %v", err)
	}
	if err := sib.Detach(1); err != nil {
		t.Fatalf("detach: %v", err)
	}
	wantErr(t, sib.Detach(1), "resource 1: unknown handle")

	sib.Close()
	wantErr(t, sib.Attach(1), "decoder is closed")
	wantErr(t, sib.Detach(1), "decoder is closed")
}

// TestAttachUnref verifies that a decoder removes only a resource that is attached to it.
// The removal holds for the whole family, and no decoder keeps the handle after it.
// A new resource with the same handle must not reach a decoder that held the old one.
func TestAttachUnref(t *testing.T) {
	root, sib, _ := newAttachFamily(t)
	other := mustSibling(t, root)

	mustCreateResource(t, root, bufArgs(5, 8))
	if err := sib.Attach(5); err != nil {
		t.Fatalf("attach: %v", err)
	}
	wantErr(t, other.UnrefResource(5), "resource 5: unknown handle")
	if _, err := root.Get(bufBox(5, 0, 4)); err != nil {
		t.Fatalf("the root lost resource 5 after a refused unref: %v", err)
	}

	if err := sib.UnrefResource(5); err != nil {
		t.Fatalf("unref: %v", err)
	}
	_, err := root.Get(bufBox(5, 0, 4))
	wantErr(t, err, "resource 5: unknown handle")

	// A new resource 5 belongs to the decoder that made it.
	mustCreateResource(t, other, bufArgs(5, 8))
	secret := []byte{9, 8, 7, 6}
	if err := other.Put(bufBox(5, 0, 4), secret); err != nil {
		t.Fatalf("put: %v", err)
	}
	for name, d := range map[string]*Decoder{"root": root, "sibling": sib} {
		got, err := d.Get(bufBox(5, 0, 4))
		if err == nil {
			t.Fatalf("%s reads the new resource 5 through a stale attachment: % x", name, got)
		}
		wantErr(t, err, "resource 5: unknown handle")
	}
	got, err := other.Get(bufBox(5, 0, 4))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("owner get = % x, %v; want % x", got, err, secret)
	}
}

// TestAttachHolders verifies that a resource lives while a decoder has it attached. The last Detach,
// and the close of the last decoder that holds it, remove the resource.
func TestAttachHolders(t *testing.T) {
	dev := newDrawDevice()
	root := newDecoder(dev)
	t.Cleanup(root.Close)
	sib := mustSibling(t, root)
	closed := func(name string) int { return countCalls(dev.calls, name+" close") }

	// Detach of the last holder removes the resource.
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4))
	if err := root.Detach(1); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if n := closed("texture1"); n != 1 {
		t.Fatalf("texture1 closed %d times after the last Detach, want 1", n)
	}
	wantErr(t, sib.Attach(1), "resource 1: unknown handle")
	mustCreateResource(t, sib, texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4)) // the handle is free again

	// Detach of one holder keeps the resource for the other.
	mustCreateResource(t, root, texArgs(2, proto.FormatR8G8B8A8Unorm, 4, 4))
	if err := sib.Attach(2); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := root.Detach(2); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if n := closed("texture3"); n != 0 {
		t.Fatalf("texture3 closed %d times while the sibling holds it, want 0", n)
	}
	if _, err := sib.Get(onePixel(2)); err != nil {
		t.Fatalf("get: %v", err)
	}

	// Closing the last holder removes the resource, and closing another decoder does not.
	mustCreateResource(t, root, texArgs(3, proto.FormatR8G8B8A8Unorm, 4, 4))
	if err := sib.Attach(3); err != nil {
		t.Fatalf("attach: %v", err)
	}
	third := mustSibling(t, root)
	third.Close()

	// A decoder that closes removes at once a resource that no other decoder holds.
	lone := mustSibling(t, root)
	mustCreateResource(t, lone, texArgs(4, proto.FormatR8G8B8A8Unorm, 4, 4))
	lone.Close()
	if n := closed("texture5"); n != 1 {
		t.Fatalf("texture5 closed %d times after its only holder closed, want 1", n)
	}
	wantErr(t, sib.Attach(4), "resource 4: unknown handle")
	root.Close()
	if n := closed("texture4"); n != 0 {
		t.Fatalf("texture4 closed %d times while the sibling holds it, want 0", n)
	}
	if _, err := sib.Get(onePixel(3)); err != nil {
		t.Fatalf("get after the root closed: %v", err)
	}
	sib.Close()
	if n := closed("texture4"); n != 1 {
		t.Fatalf("texture4 closed %d times after the last holder closed, want 1", n)
	}
}
