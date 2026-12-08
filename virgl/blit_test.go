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
	"encoding/binary"
	"slices"
	"testing"

	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// Paths of the copy recordings. The replay tests on Windows use them too.
const (
	blitCopySub = "testdata/limited/copysub.stream"
	blitCopyImg = "testdata/limited/copyimg.stream"
	blitCopyRGB = "testdata/limited/copyrgb.stream"
	blitCopyPB  = "testdata/limited/copypb.stream"
	blitMipmap  = "testdata/limited/mipmap.stream"
)

// recordedResources returns the arguments of each RESOURCE_CREATE message of the recording at path.
func recordedResources(t *testing.T, path string) []vtest.ResourceArgs {
	t.Helper()
	msgs, err := proto.ReadStream(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []vtest.ResourceArgs
	for _, m := range msgs {
		if m.Server || len(m.Data) < 8 || binary.LittleEndian.Uint32(m.Data[4:8]) != proto.MsgResourceCreate {
			continue
		}
		w, err := proto.Words(m.Data[8:])
		if err != nil || len(w) < 10 {
			t.Fatalf("%s: RESOURCE_CREATE of %d bytes: %v", path, len(m.Data), err)
		}
		out = append(out, vtest.ResourceArgs{
			Handle: w[0], Target: w[1], Format: w[2], Bind: w[3], Width: w[4], Height: w[5],
			Depth: w[6], ArraySize: w[7], LastLevel: w[8], Samples: w[9],
		})
	}
	return out
}

// recordedCommands returns the words after the header of each command cmd of the recording at path.
func recordedCommands(t *testing.T, path string, cmd uint8) [][]uint32 {
	t.Helper()
	var out [][]uint32
	for _, words := range submitWords(t, path) {
		for len(words) > 0 {
			c, _, args, rest, err := proto.Next(words)
			if err != nil {
				t.Fatal(err)
			}
			if c == cmd {
				out = append(out, slices.Clone(args))
			}
			words = rest
		}
	}
	return out
}

// TestBlitRecordedWords decodes the BLIT of each copy recording on a fake device. The resources come
// from the RESOURCE_CREATE messages of the recording, so texture N is the Nth texture of the recording.
func TestBlitRecordedWords(t *testing.T) {
	cases := []struct {
		name, path string
		words      []uint32 // the BLIT words of the recording, which the test confirms
		want       string   // the device call
	}{
		{"copysub", blitCopySub,
			[]uint32{0xf, 0, 0, 2, 0, 67, 8, 4, 0, 24, 20, 1, 3, 0, 67, 12, 16, 0, 24, 20, 1},
			"copy texture3 rect=(12,16)-(36,36) to texture2 at=(8,4) flip=false"},
		{"copyimg", blitCopyImg,
			[]uint32{0xf, 0, 0, 4, 0, 67, 0, 0, 0, 32, 16, 1, 2, 0, 67, 20, 10, 0, 32, 16, 1},
			"copy texture2 rect=(20,10)-(52,26) to texture3 at=(0,0) flip=false"},
		{"copyrgb", blitCopyRGB,
			[]uint32{0xf, 0, 0, 2, 0, 134, 6, 10, 0, 28, 18, 1, 3, 0, 67, 20, 8, 0, 28, 18, 1},
			"copy texture3 rect=(20,8)-(48,26) to texture2 at=(6,10) flip=false"},
		{"copypb", blitCopyPB,
			[]uint32{0xf, 0, 0, 3, 0, 67, 8, 4, 0, 24, 20, 1, 2, 0, 1, 12, 48, 0, 24, 0xffffffec, 1},
			"copy texture2 rect=(12,28)-(36,48) to texture3 at=(8,4) flip=true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blits := recordedCommands(t, c.path, proto.CmdBlit)
			if len(blits) != 1 || !slices.Equal(blits[0], c.words) {
				t.Fatalf("the recording holds the BLIT words %#x, want one BLIT %#x", blits, c.words)
			}
			dec, dev := newFakeDecoder(t)
			for _, a := range recordedResources(t, c.path) {
				mustCreateResource(t, dec, a)
			}
			dev.calls = nil
			mustSubmit(t, dec, cmdWords(proto.CmdBlit, 0, blits[0]...))
			if !slices.Equal(dev.calls, []string{c.want}) {
				t.Fatalf("device calls %q, want %q", dev.calls, c.want)
			}
		})
	}
}

// TestBlitMipmapRefused decodes the commands of glGenerateMipmap. RESOURCE_COPY_REGION is not supported,
// and each of the six BLITs has the linear filter, which the decoder refuses before it reads a resource.
func TestBlitMipmapRefused(t *testing.T) {
	dec, dev := newFakeDecoder(t)
	regions := recordedCommands(t, blitMipmap, proto.CmdResourceCopyRegion)
	if len(regions) != 1 {
		t.Fatalf("the recording holds %d RESOURCE_COPY_REGION commands, want 1", len(regions))
	}
	err := dec.Submit(cmdWords(proto.CmdResourceCopyRegion, 0, regions[0]...))
	wantCommandErr(t, err, 0, "RESOURCE_COPY_REGION", "not supported")
	blits := recordedCommands(t, blitMipmap, proto.CmdBlit)
	if len(blits) != 6 {
		t.Fatalf("the recording holds %d BLIT commands, want 6", len(blits))
	}
	for i, b := range blits {
		if b[0] != 0x10f || b[4] != uint32(i+1) || b[13] != uint32(i) {
			t.Fatalf("BLIT %d has word 0 %#x, destination level %d, and source level %d, want 0x10f, %d, and %d",
				i, b[0], b[4], b[13], i+1, i)
		}
		err := dec.Submit(cmdWords(proto.CmdBlit, 0, b...))
		wantCommandErr(t, err, 0, "BLIT", "the linear filter is not supported")
	}
	if len(dev.calls) != 0 {
		t.Fatalf("device calls %q, want none", dev.calls)
	}
}

// blitBase is the BLIT of the scene copysub: resource 3 at (12, 16) to resource 2 at (8, 4), 24 x 20 texels.
var blitBase = []uint32{0xf, 0, 0, 2, 0, 67, 8, 4, 0, 24, 20, 1, 3, 0, 67, 12, 16, 0, 24, 20, 1}

// blitBaseCall is the device call of blitBase on the fixture of newBlitFixture.
const blitBaseCall = "copy texture3 rect=(12,16)-(36,36) to texture2 at=(8,4) flip=false"

// newBlitFixture returns a fake decoder with the resources of the BLIT tests and no recorded call.
// Resources 1 to 3 are textures of format 67, and resource 4 is a buffer. Resource 5 has format 134,
// resource 6 is a depth texture, and resource 7 is a depth record. Resource 8 has format 64, and
// resource 9 has format 1. Each texture is 64 x 64.
func newBlitFixture(t *testing.T) (*Decoder, *fakeDevice) {
	t.Helper()
	dec, dev := newFakeDecoder(t)
	for _, a := range []vtest.ResourceArgs{
		texArgs(1, proto.FormatR8G8B8A8Unorm, 64, 64),
		texArgs(2, proto.FormatR8G8B8A8Unorm, 64, 64),
		texArgs(3, proto.FormatR8G8B8A8Unorm, 64, 64),
		bufArgs(4, 96),
		texArgs(5, proto.FormatR8G8B8X8Unorm, 64, 64),
		depthTexArgs(6, 64, 64, proto.BindDepthStencil|proto.BindSamplerView),
		depthArgs(7, 64, 64),
		texArgs(8, proto.FormatR8Unorm, 64, 64),
		texArgs(9, proto.FormatB8G8R8A8Unorm, 64, 64),
	} {
		mustCreateResource(t, dec, a)
	}
	dev.calls = nil
	return dec, dev
}

// blitEdit returns blitBase with word i set to v for each pair (i, v) of pairs.
func blitEdit(pairs ...int64) []uint32 {
	w := slices.Clone(blitBase)
	for i := 0; i+1 < len(pairs); i += 2 {
		w[pairs[i]] = uint32(pairs[i+1])
	}
	return w
}

// TestBlitAccepted runs BLITs that the decoder accepts. They flip the source rows, swap the B and R
// bytes, copy into an X format, and copy at the far corners. An empty box calls nothing.
func TestBlitAccepted(t *testing.T) {
	cases := []struct {
		name  string
		words []uint32
		want  []string
	}{
		{"copysub", blitBase, []string{blitBaseCall}},
		{"flip", blitEdit(16, 48, 19, -20), []string{"copy texture3 rect=(12,28)-(36,48) to texture2 at=(8,4) flip=true"}},
		{"flip of the whole texture", blitEdit(6, 0, 7, 0, 9, 64, 10, 64, 15, 0, 16, 64, 18, 64, 19, -64),
			[]string{"copy texture3 rect=(0,0)-(64,64) to texture2 at=(0,0) flip=true"}},
		{"swap", blitEdit(12, 9, 14, 1), []string{"copy texture7 rect=(12,16)-(36,36) to texture2 at=(8,4) flip=false"}},
		{"into an X format", blitEdit(3, 5, 5, 134), []string{"copy texture3 rect=(12,16)-(36,36) to texture4 at=(8,4) flip=false"}},
		{"far corners", blitEdit(6, 40, 7, 44, 15, 0, 16, 0),
			[]string{"copy texture3 rect=(0,0)-(24,20) to texture2 at=(40,44) flip=false"}},
		{"empty width", blitEdit(9, 0, 18, 0), nil},
		{"empty height", blitEdit(10, 0, 19, 0), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec, dev := newBlitFixture(t)
			mustSubmit(t, dec, cmdWords(proto.CmdBlit, 0, c.words...))
			if !slices.Equal(dev.calls, c.want) {
				t.Fatalf("device calls %q, want %q", dev.calls, c.want)
			}
		})
	}
}

// TestBlitRefusals refuses each BLIT that the decoder cannot run, with the reason, and calls nothing.
// The decoder continues: the BLIT of copysub runs after each refusal.
func TestBlitRefusals(t *testing.T) {
	cases := []struct {
		name  string
		words []uint32
		text  string
	}{
		{"20 words", blitBase[:20], "got 20 words, want 21"},
		{"22 words", append(slices.Clone(blitBase), 0), "got 22 words, want 21"},
		{"linear filter", blitEdit(0, 0x10f), "the linear filter is not supported"},
		{"unknown bit", blitEdit(0, 0x20f), "word 0 0x20f has a bit other than the mask and the filter"},
		{"mask without alpha", blitEdit(0, 0x7), "mask 0x7, want 0xf"},
		{"mask 0", blitEdit(0, 0), "mask 0x0, want 0xf"},
		{"word 1", blitEdit(1, 1), "word 1 is 0x1, want 0"},
		{"word 2", blitEdit(2, 0x10001), "word 2 is 0x10001, want 0"},
		{"destination level", blitEdit(4, 1), "destination level 1, want 0"},
		{"source level", blitEdit(13, 1), "source level 1, want 0"},
		{"destination depth format", blitEdit(3, 6, 5, 20), "destination format 20 is a depth format"},
		{"source depth record", blitEdit(12, 7, 14, 18), "source format 18 is a depth format"},
		{"destination depth 2", blitEdit(11, 2), "destination depth 2, want 1"},
		{"source depth 0", blitEdit(20, 0), "source depth 0, want 1"},
		{"destination z", blitEdit(8, 1), "destination z 1, want 0"},
		{"source z", blitEdit(17, 1), "source z 1, want 0"},
		{"unknown resource", blitEdit(12, 99), "resource 99: unknown handle"},
		{"buffer", blitEdit(12, 4, 14, 64), "resource 4: not a color texture"},
		{"format word", blitEdit(14, 1), "source format 1, resource 3 has format 67"},
		{"scale of the width", blitEdit(9, 25), "the destination box is 25 x 20 and the source box is 24 x 20, a scale is not supported"},
		{"scale of the height", blitEdit(10, 19), "the destination box is 24 x 19 and the source box is 24 x 20, a scale is not supported"},
		{"scale of a flip", blitEdit(16, 48, 19, -19), "the destination box is 24 x 20 and the source box is 24 x 19, a scale is not supported"},
		{"negative source width", blitEdit(18, -24), "source width -24, want at least 0"},
		{"negative destination width", blitEdit(9, -24), "destination width -24, want at least 0"},
		{"negative destination height", blitEdit(10, -20), "destination height -20, want at least 0"},
		{"source columns outside", blitEdit(15, 41), "source columns 41 to 65 are outside the width 64 of resource 3"},
		{"source rows outside", blitEdit(16, 45), "source rows 45 to 65 are outside the height 64 of resource 3"},
		{"flipped rows outside", blitEdit(16, 10, 19, -20), "source rows -10 to 10 are outside the height 64 of resource 3"},
		{"negative source x", blitEdit(15, -1), "source columns -1 to 23 are outside the width 64 of resource 3"},
		{"destination columns outside", blitEdit(6, 41), "destination columns 41 to 65 are outside the width 64 of resource 2"},
		{"destination rows outside", blitEdit(7, -4), "destination rows -4 to 16 are outside the height 64 of resource 2"},
		{"one resource", blitEdit(12, 2), "the source and the destination are resource 2"},
		{"X into A", blitEdit(12, 5, 14, 134), "a copy from format 3 to format 1 writes alpha from an unused byte"},
		{"R8 into RGBA8", blitEdit(12, 8, 14, 64), "a copy from format 10 to format 1 is not supported"},
	}
	dec, dev := newBlitFixture(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dev.calls = nil
			wantCommandErr(t, dec.Submit(cmdWords(proto.CmdBlit, 0, c.words...)), 0, "BLIT", c.text)
			if len(dev.calls) != 0 {
				t.Fatalf("device calls %q after the refusal, want none", dev.calls)
			}
			mustSubmit(t, dec, cmdWords(proto.CmdBlit, 0, blitBase...))
			if !slices.Equal(dev.calls, []string{blitBaseCall}) {
				t.Fatalf("device calls %q after the refusal and the BLIT of copysub, want %q", dev.calls, blitBaseCall)
			}
		})
	}
}

// TestBlitDeviceError returns the error of the device with the resources of the copy.
func TestBlitDeviceError(t *testing.T) {
	dec, dev := newBlitFixture(t)
	dev.fail["copy"] = true
	err := dec.Submit(cmdWords(proto.CmdBlit, 0, blitBase...))
	wantCommandErr(t, err, 0, "BLIT", "copy from resource 3 to resource 2: copy: fake failure")
}

// TestBlitCountsDraws counts a BLIT toward the draw limit of its submit, as a draw of zero vertices.
func TestBlitCountsDraws(t *testing.T) {
	dec, _ := newBlitFixture(t)
	mustSubmit(t, dec, flat(repeatClears(maxSubmitDraws-1), cmdWords(proto.CmdBlit, 0, blitBase...)))
	err := dec.Submit(flat(repeatClears(maxSubmitDraws), cmdWords(proto.CmdBlit, 0, blitBase...)))
	wantCommandErr(t, err, maxSubmitDraws, "BLIT", "submit has 65537 draws and clears, the limit is 65536")
}
