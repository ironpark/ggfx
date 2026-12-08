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
	"errors"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// mustSibling returns a sibling of d. The test closes the sibling when it ends.
func mustSibling(t *testing.T, d *Decoder) *Decoder {
	t.Helper()
	s, err := d.NewSibling()
	if err != nil {
		t.Fatalf("NewSibling: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// onePixel is the transfer of the first texel of a texture.
func onePixel(handle uint32) vtest.Transfer {
	return vtest.Transfer{Handle: handle, W: 1, H: 1, D: 1, Size: 4}
}

// mustAttach attaches the resources to d and fails the test on an error.
func mustAttach(t *testing.T, d *Decoder, handles ...uint32) {
	t.Helper()
	for _, h := range handles {
		if err := d.Attach(h); err != nil {
			t.Fatalf("attach %d: %v", h, err)
		}
	}
}

// TestSiblingSharedResource creates the resources in the root, attaches them to a sibling, and draws
// into them from the sibling. The bytes that one decoder puts are the bytes that the other decoder gets.
func TestSiblingSharedResource(t *testing.T) {
	dev := newDrawDevice()
	root := NewDecoder(dev)
	t.Cleanup(root.Close)
	sib := mustSibling(t, root)

	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	mustCreateResource(t, root, bufArgs(3, 12))
	mustAttach(t, sib, 1, 2, 3)
	for _, g := range drawGroups() {
		mustSubmit(t, sib, g.words)
	}
	mustSubmit(t, sib, plainDraw(3))
	wantCounts(t, dev, 1, 1)
	wantBaseCall(t, dev.draws[0])

	want := []byte{1, 2, 3, 4}
	if err := sib.Put(bufBox(2, 0, 4), want); err != nil {
		t.Fatalf("sibling put: %v", err)
	}
	got, err := root.Get(bufBox(2, 0, 4))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("root get = % x, %v; want % x", got, err, want)
	}

	// A resource that the sibling creates is in the table of the family. The root reaches it after Attach.
	mustCreateResource(t, sib, bufArgs(5, 8))
	wantErr(t, root.CreateResource(bufArgs(5, 8)), "handle is already in use")
	_, err = root.Get(bufBox(5, 0, 4))
	wantErr(t, err, "resource 5: unknown handle")
	mustAttach(t, root, 5)
	if err := root.UnrefResource(5); err != nil {
		t.Fatalf("root unref: %v", err)
	}
	_, err = sib.Get(bufBox(5, 0, 4))
	wantErr(t, err, "resource 5: unknown handle")
}

// TestSiblingObjectsAreSeparate verifies that the objects, the bound state, and the sub-contexts of
// one decoder are not visible to its siblings.
func TestSiblingObjectsAreSeparate(t *testing.T) {
	dev := newDrawDevice()
	root := NewDecoder(dev)
	t.Cleanup(root.Close)
	sib := mustSibling(t, root)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))

	mustSubmit(t, root, flat(surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 1)))
	wantFramebuffer(t, root, fbState{color: 1})
	wantFramebuffer(t, sib, fbState{})
	wantCommandErr(t, sib.Submit(framebufferCmd(0, 1)), 0, "SET_FRAMEBUFFER_STATE", "SURFACE handle 1: unknown handle")

	// The sibling creates its own surface under the same handle.
	mustSubmit(t, sib, flat(surfaceCmd(1, 1, proto.FormatR8G8B8A8Unorm), framebufferCmd(0, 1)))
	wantFramebuffer(t, sib, fbState{color: 1})

	// A sub-context of the root has no ID in the sibling.
	mustSubmit(t, root, cmdWords(proto.CmdCreateSubCtx, 0, 7))
	wantCommandErr(t, sib.Submit(cmdWords(proto.CmdSetSubCtx, 0, 7)), 0, "SET_SUB_CTX", "sub-context 7: unknown ID")

	// Destroying the surface of the root keeps the surface of the sibling.
	mustSubmit(t, root, cmdWords(proto.CmdDestroyObject, proto.ObjectSurface, 1))
	wantCommandErr(t, root.Submit(framebufferCmd(0, 1)), 0, "SET_FRAMEBUFFER_STATE", "SURFACE handle 1: unknown handle")
	mustSubmit(t, sib, framebufferCmd(0, 1))
}

// TestSiblingClose verifies that the resources stay until the last decoder of the family closes, in any
// order of closing. The device belongs to the caller of NewDecoder, so no decoder closes it.
func TestSiblingClose(t *testing.T) {
	dev := newDrawDevice()
	root := NewDecoder(dev)
	t.Cleanup(root.Close)
	first, second := mustSibling(t, root), mustSibling(t, root)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4))
	mustAttach(t, first, 1)
	mustAttach(t, second, 1)
	textureClosed := func() int { return countCalls(dev.calls, "texture1 close") }

	first.Close()
	first.Close() // a second call does nothing
	if n := textureClosed(); n != 0 {
		t.Fatalf("texture1 closed %d times after a sibling closed, want 0", n)
	}
	if _, err := first.Get(onePixel(1)); err == nil {
		t.Fatal("a closed sibling serves a get")
	}
	if _, err := second.Get(onePixel(1)); err != nil {
		t.Fatalf("get through the other sibling: %v", err)
	}

	root.Close()
	if n := textureClosed(); n != 0 {
		t.Fatalf("texture1 closed %d times after the root closed, want 0", n)
	}
	if _, err := second.Get(onePixel(1)); err != nil {
		t.Fatalf("get after the root closed: %v", err)
	}
	mustCreateResource(t, second, bufArgs(2, 8))

	second.Close()
	if n := textureClosed(); n != 1 {
		t.Fatalf("texture1 closed %d times after the last close, want 1", n)
	}
	second.Close()
	if n := textureClosed(); n != 1 {
		t.Fatalf("texture1 closed %d times after a second close, want 1", n)
	}
	if n := countCalls(dev.calls, "device close"); n != 0 {
		t.Fatalf("the device closed %d times, want 0 because the caller owns it", n)
	}
	_, err := second.NewSibling()
	wantErr(t, err, "decoder is closed")
}

// TestSiblingKeepsPipelines verifies that a sibling closes its own pipelines only. A draw of the root
// after the close uses the pipeline that it had before.
func TestSiblingKeepsPipelines(t *testing.T) {
	dev := newDrawDevice()
	root := NewDecoder(dev)
	t.Cleanup(root.Close)
	sib := mustSibling(t, root)
	mustCreateResource(t, root, texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64))
	mustCreateResource(t, root, bufArgs(2, 96))
	mustCreateResource(t, root, bufArgs(3, 12))
	mustAttach(t, sib, 1, 2, 3)
	for _, d := range []*Decoder{root, sib} {
		for _, g := range drawGroups() {
			mustSubmit(t, d, g.words)
		}
		mustSubmit(t, d, plainDraw(3))
	}
	if len(dev.draws) != 2 {
		t.Fatalf("%d draws, want 2", len(dev.draws))
	}
	rootPipe := pipeName(t, dev.draws[0].Pipeline)
	sibPipe := pipeName(t, dev.draws[1].Pipeline)
	if sibPipe == rootPipe {
		t.Fatalf("both decoders drew with %s, want a pipeline of each", rootPipe)
	}

	sib.Close()
	if n := countCalls(dev.calls, sibPipe+" close"); n != 1 {
		t.Fatalf("%s of the sibling closed %d times when the sibling closed, want 1", sibPipe, n)
	}
	if n := countCalls(dev.calls, rootPipe+" close"); n != 0 {
		t.Fatalf("%s of the root closed %d times after a sibling closed, want 0", rootPipe, n)
	}
	mustSubmit(t, root, plainDraw(3))
	if len(dev.draws) != 3 {
		t.Fatalf("%d draws, want 3", len(dev.draws))
	}
	if got := pipeName(t, dev.draws[2].Pipeline); got != rootPipe {
		t.Fatalf("draw of the root after the close used %s, want %s", got, rootPipe)
	}
}

// TestSiblingResourceLimits verifies that the limits of the resource table count the whole family.
func TestSiblingResourceLimits(t *testing.T) {
	root, _ := newFakeDecoder(t)
	sib := mustSibling(t, root)
	// Four depth records of 8192 x 8192 x 4 bytes make exactly 1 GiB. They make no GPU object.
	for h := uint32(1); h <= 4; h++ {
		owner := root
		if h%2 == 0 {
			owner = sib
		}
		mustCreateResource(t, owner, depthArgs(h, 8192, 8192))
	}
	wantErr(t, root.CreateResource(bufArgs(5, 1)), "the limit is 1073741824")
	wantErr(t, sib.CreateResource(bufArgs(5, 1)), "the limit is 1073741824")

	// A record that its owner removes makes room for the other decoder.
	if err := sib.UnrefResource(2); err != nil {
		t.Fatalf("unref: %v", err)
	}
	mustCreateResource(t, root, depthArgs(5, 8192, 8192))
}

// TestSiblingCaps verifies that a sibling reports the capability sets of its root, as copies.
func TestSiblingCaps(t *testing.T) {
	root, _ := newFakeDecoder(t)
	sib := mustSibling(t, root)
	want1, want2 := root.Caps()
	got1, got2 := sib.Caps()
	if !bytes.Equal(got1, want1) || !bytes.Equal(got2, want2) {
		t.Fatal("the capability sets of the sibling differ from the root")
	}
	got1[0] ^= 0xff
	again1, _ := root.Caps()
	if !bytes.Equal(again1, want1) {
		t.Fatal("a change of the sibling copy changed the root")
	}
}

// TestDeviceLostIsTheLossOfTheFamilyDevice verifies that the root and a sibling report the loss of the
// device that the family shares, and no loss while that device works. A closed decoder gives an error,
// as each other method does after Close.
func TestDeviceLostIsTheLossOfTheFamilyDevice(t *testing.T) {
	root, dev := newFakeDecoder(t)
	sib := mustSibling(t, root)
	decoders := []struct {
		name string
		dec  *Decoder
	}{{"root", root}, {"sibling", sib}}
	for _, d := range decoders {
		if err := d.dec.DeviceLost(); err != nil {
			t.Fatalf("DeviceLost() of the %s with a working device = %v, want nil", d.name, err)
		}
	}

	reason := errors.New("the device is removed: test reason")
	dev.lost = reason
	for _, d := range decoders {
		if err := d.dec.DeviceLost(); !errors.Is(err, reason) {
			t.Fatalf("DeviceLost() of the %s with a lost device = %v, want %v", d.name, err, reason)
		}
	}

	dev.lost = nil
	sib.Close()
	if err := sib.DeviceLost(); !errors.Is(err, errClosed) {
		t.Fatalf("DeviceLost() of a closed sibling = %v, want %v", err, errClosed)
	}
	if err := root.DeviceLost(); err != nil {
		t.Fatalf("DeviceLost() of the root after the close of a sibling = %v, want nil", err)
	}
}
