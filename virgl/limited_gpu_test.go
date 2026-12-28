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

//go:build windows || darwin || (linux && (amd64 || arm64))

package virgl

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// streamClass is what the decoder does with a recording of testdata/limited.
type streamClass uint8

const (
	// classRender is a scene that the decoder serves to its end. The test compares its pixels with the
	// pixels of virgl_test_server.
	classRender streamClass = iota + 1
	// classRefused is a scene with a request that the decoder refuses for a known reason.
	classRefused
	// classProbe is a recording of the words of protocol fields. Its picture has no meaning.
	classProbe
)

// String names the class in a test message.
func (c streamClass) String() string {
	switch c {
	case classRender:
		return "render"
	case classRefused:
		return "refused"
	case classProbe:
		return "probe"
	}
	return fmt.Sprintf("class %d", uint8(c))
}

// limitedStream is one recording of testdata/limited and its test on a device.
type limitedStream struct {
	name  string // the file is testdata/limited/<name>.stream
	class streamClass
	run   func(t *testing.T, d gpu3d.Device, path string)
}

// Number of streams of each class, and the names of the streams that are not scenes that render.
var (
	limitedClassCounts = map[streamClass]int{classRender: 25, classRefused: 5, classProbe: 1}
	limitedRefused     = []string{"mipmap", "offset2", "pointcoord", "stencilref2", "vformats"}
	limitedProbes      = []string{"probe"}
)

// limitedStreams is the table of the recordings of testdata/limited. TestLimitedStreamTaxonomy requires
// each file of the directory in it exactly once, and TestLimitedStreams runs each entry on each device.
var limitedStreams = []limitedStream{
	// Compares, sign, POW, EX2, and DIV. The compare and sign cells must be equal. The cells of POW, EX2,
	// and DIV may differ by 2.
	{"arith", classRender, renderScene(1, arithTolerance)},
	// UIF and ELSE with a uniform and with a varying condition, a discard inside a branch, nested
	// branches, and samples inside branches.
	{"branch", classRender, renderScene(1, exactTolerance)},
	// One clear and one pixel read. The pixel may differ by 1.
	{"clear", classRender, renderReplies(verifyReplies)},
	// The constant attributes of glVertexAttrib4f. Mesa sends a vertex buffer with the stride 0.
	{"constattr", classRender, renderScene(1, exactTolerance)},
	// The copy scenes copy between two textures, into a new texture, from the pbuffer, and into an RGB
	// texture. The second read of copyrgb is the RGB texture, whose X byte reads as 255.
	{"copyimg", classRender, renderSceneWith(1, exactPixels)},
	{"copypb", classRender, renderSceneWith(1, exactPixels)},
	{"copyrgb", classRender, renderSceneWith(2, copyRGBPixels)},
	{"copysub", classRender, renderSceneWith(1, exactPixels)},
	// The depth and stencil scenes draw into a framebuffer object and into the pbuffer, so each one holds
	// two pixel reads.
	{"depth", classRender, renderScene(2, exactTolerance)},
	{"depthtex", classRender, renderScene(2, exactTolerance)},
	// DDX and DDY, with a positive viewport scale y and with a negative one. Mesa multiplies the operand
	// of DDY by -1 for the pbuffer, so DDY gives the same pixels for both.
	{"deriv", classRender, renderScene(2, exactTolerance)},
	{"dsafields", classRender, renderScene(2, exactTolerance)},
	{"dsclear", classRender, renderScene(2, exactTolerance)},
	// Draws of four instances, one instance, and no instances with an element of the divisor 1. Then an
	// indexed draw of two instances and a draw with the divisors 1 and 2.
	{"instanced", classRender, renderScene(1, exactTolerance)},
	// Int arithmetic and the uniform array with a computed index.
	{"integer", classRender, renderScene(1, exactTolerance)},
	// Discard and gl_FragCoord, with a positive viewport scale y and with a negative one.
	{"kill", classRender, renderScene(2, exactTolerance)},
	// Points, lines, strips, loops, and fans. One line changes its color from red to blue, and each
	// channel of its pixels may differ by 1.
	{"lines", classRender, renderScene(1, linesTolerance)},
	// Nested loops with BRK, a loop with a bound that differs between pixels and a sample inside it, and
	// a discard inside a loop.
	{"loop", classRender, renderScene(1, exactTolerance)},
	{"mipmap", classRefused, refusedStreams["mipmap"].run},
	{"offset", classRender, renderScene(2, exactTolerance)},
	{"offset2", classRefused, refusedStreams["offset2"].run},
	{"pointcoord", classRefused, refusedStreams["pointcoord"].run},
	{"probe", classProbe, runProbe},
	// Two quads in one index buffer, uniform changes, a scissor, a blend, and a buffer update. Each pixel
	// may differ by 2.
	{"scene", classRender, renderReplies(verifyDrawReplies)},
	{"stencil", classRender, renderScene(2, exactTolerance)},
	{"stencilref", classRender, renderScene(2, exactTolerance)},
	{"stencilref2", classRefused, refusedStreams["stencilref2"].run},
	// The cells with the nearest texel must be equal, and the linear cells may differ by 2.
	{"texture", classRender, renderReplies(verifyTextureReplies)},
	// One triangle. Each pixel may differ by 2.
	{"triangle", classRender, renderReplies(verifyDrawReplies)},
	// The 2 unsigned shorts that are not normalized, format 53, from a buffer, from an interleaved
	// buffer, from a vertex array object, and from a client array.
	{"ushort2", classRender, renderScene(1, exactTolerance)},
	{"vformats", classRefused, refusedStreams["vformats"].run},
}

// limitedPath returns the path of the recording name of testdata/limited.
func limitedPath(name string) string {
	return "testdata/limited/" + name + ".stream"
}

// renderScene returns the test of a scene with reads pixel reads of the whole 64 x 64 target. Pixel (x, y)
// may differ by tol(x, y) in each channel from the pixel of virgl_test_server.
func renderScene(reads int, tol func(x, y int) int) func(t *testing.T, d gpu3d.Device, path string) {
	return func(t *testing.T, d gpu3d.Device, path string) {
		t.Helper()
		replayScene(t, d, path, reads, tol)
	}
}

// renderSceneWith returns the test of a scene with reads pixel reads of the whole 64 x 64 target, which
// verify compares.
func renderSceneWith(reads int, verify readVerifier) func(t *testing.T, d gpu3d.Device, path string) {
	return func(t *testing.T, d gpu3d.Device, path string) {
		t.Helper()
		replaySceneWith(t, d, path, reads, verify)
	}
}

// renderReplies returns the test of a scene whose replies verify compares with the recording.
func renderReplies(verify func(t *testing.T, got []byte, want [][]byte, adapter string)) func(t *testing.T, d gpu3d.Device, path string) {
	return func(t *testing.T, d gpu3d.Device, path string) {
		t.Helper()
		_, replies := splitRecording(t, path)
		dec := newDecoder(d)
		t.Cleanup(dec.Close)
		verify(t, replayRecording(t, path, dec), replies, d.AdapterName())
	}
}

// linesTolerance gives the pixels of the line that changes its color the tolerance 1.
func linesTolerance(x, y int) int {
	if y == 6 && x >= 50 {
		return 1
	}
	return 0
}

// TestLimitedStreamTaxonomy verifies that the table limitedStreams holds each recording of testdata/limited
// exactly once: 25 scenes that render, 5 scenes that the decoder refuses, and 1 probe. So a new recording
// fails this test until it has a class and a test, and no recording leaves the tests without a notice. The
// test needs no device.
func TestLimitedStreamTaxonomy(t *testing.T) {
	files, err := filepath.Glob(limitedPath("*"))
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range limitedClassCounts {
		total += n
	}
	if len(files) != total {
		t.Errorf("testdata/limited holds %d streams, want %d", len(files), total)
	}
	entries := map[string]int{}
	counts := map[streamClass]int{}
	classes := map[streamClass][]string{}
	for _, s := range limitedStreams {
		entries[s.name]++
		counts[s.class]++
		classes[s.class] = append(classes[s.class], s.name)
		if _, ok := limitedClassCounts[s.class]; !ok {
			t.Errorf("stream %s has the unknown %v", s.name, s.class)
		}
		if s.run == nil {
			t.Errorf("stream %s has no test", s.name)
		}
	}
	onDisk := map[string]bool{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".stream")
		onDisk[name] = true
		if n := entries[name]; n != 1 {
			t.Errorf("stream %s is in the table %d times, want 1", name, n)
		}
	}
	for name := range entries {
		if !onDisk[name] {
			t.Errorf("the table names %s, and testdata/limited has no such stream", name)
		}
	}
	for class, want := range limitedClassCounts {
		if counts[class] != want {
			t.Errorf("%d streams of the class %v, want %d", counts[class], class, want)
		}
	}
	for class, want := range map[streamClass][]string{classRefused: limitedRefused, classProbe: limitedProbes} {
		got := slices.Clone(classes[class])
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("streams of the class %v: %v, want %v", class, got, want)
		}
	}
	for _, name := range limitedRefused {
		if _, ok := refusedStreams[name]; !ok {
			t.Errorf("stream %s has no refusal", name)
		}
	}
	if len(refusedStreams) != len(limitedRefused) {
		t.Errorf("%d refusals, want %d", len(refusedStreams), len(limitedRefused))
	}
}

// TestLimitedStreams runs each recording of testdata/limited on each device. A scene that renders must give
// the pixels of virgl_test_server within the tolerance of the scene. A refused scene must be refused at its
// request, with the requests before and after it served. The probe must give its sampler states to the
// device.
func TestLimitedStreams(t *testing.T) {
	forEachGPUDevice(t, func(t *testing.T, d gpu3d.Device) {
		for _, s := range limitedStreams {
			t.Run(s.name, func(t *testing.T) {
				s.run(t, d, limitedPath(s.name))
			})
		}
	})
}

// TestLimitedRefusalPoints replays each refused scene and the probe on a device that draws nothing. The
// decoder refuses the requests, not the device, so the refusals are those of each device. The pixels are
// not compared.
func TestLimitedRefusalPoints(t *testing.T) {
	for _, name := range limitedRefused {
		t.Run(name, func(t *testing.T) {
			refusedStreams[name].replay(t, newDrawDevice(), limitedPath(name), false)
		})
	}
	t.Run("probe", func(t *testing.T) {
		probeRequests(t, newDrawDevice(), limitedProbe, false)
	})
}

// lenientBackend passes each request to a decoder and records its error. It answers a refused request as a
// success, and a refused read with zero bytes, so Serve reaches the end of a stream that the decoder
// refuses. Close keeps the decoder open for the requests of the test after the stream.
type lenientBackend struct {
	*Decoder
	errs []error // error of each request in the order of the stream, nil for a request that was served
}

var _ vtest.Backend = (*lenientBackend)(nil)

func (b *lenientBackend) CreateResource(r vtest.ResourceArgs) error {
	b.errs = append(b.errs, b.Decoder.CreateResource(r))
	return nil
}

func (b *lenientBackend) UnrefResource(handle uint32) error {
	b.errs = append(b.errs, b.Decoder.UnrefResource(handle))
	return nil
}

func (b *lenientBackend) Put(x vtest.Transfer, data []byte) error {
	b.errs = append(b.errs, b.Decoder.Put(x, data))
	return nil
}

func (b *lenientBackend) Get(x vtest.Transfer) ([]byte, error) {
	p, err := b.Decoder.Get(x)
	b.errs = append(b.errs, err)
	if err != nil {
		return make([]byte, x.Size), nil
	}
	return p, nil
}

func (b *lenientBackend) Submit(words []uint32) error {
	b.errs = append(b.errs, b.Decoder.Submit(words))
	return nil
}

// Close does nothing. The test closes the decoder.
func (b *lenientBackend) Close() {}

// refusal is one request of a stream that the decoder refuses.
type refusal struct {
	request int    // index among the RESOURCE_CREATE, RESOURCE_UNREF, TRANSFER, and SUBMIT_CMD requests
	text    string // text of the reason. For a SUBMIT_CMD, it starts with the index of the command.
}

// replayLenient serves the client messages on a new decoder of d with a lenientBackend. The requests that
// were refused must be the requests of want, each with its reason. It returns the decoder, which is open,
// and the replies.
func replayLenient(t *testing.T, d gpu3d.Device, client []byte, want []refusal) (*Decoder, []byte) {
	t.Helper()
	dec := newDecoder(d)
	t.Cleanup(dec.Close)
	b := &lenientBackend{Decoder: dec}
	var out bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(client), &out}
	if err := vtest.Serve(rw, b); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	texts := map[int]string{}
	for _, r := range want {
		if r.request >= len(b.errs) {
			t.Fatalf("the stream has %d requests, and request %d must be refused", len(b.errs), r.request)
		}
		texts[r.request] = r.text
	}
	for i, err := range b.errs {
		text, refused := texts[i]
		switch {
		case refused && (err == nil || !strings.Contains(err.Error(), text)):
			t.Errorf("request %d: error %v, want the text %q", i, err, text)
		case !refused && err != nil:
			t.Errorf("request %d: %v, want no error", i, err)
		}
	}
	return dec, out.Bytes()
}

// recoveryHandle is a resource handle and an object handle that no recording uses.
const recoveryHandle = 0x7000

// verifyRecovery creates a target on dec, clears it, and reads it. A decoder that refused a request must
// serve these requests. With pixels, the read must hold the clear color.
func verifyRecovery(t *testing.T, dec *Decoder, pixels bool) {
	t.Helper()
	const format = proto.FormatR8G8B8A8Unorm
	if err := dec.CreateResource(texArgs(recoveryHandle, format, 4, 4)); err != nil {
		t.Fatalf("after the refusal: create a target: %v", err)
	}
	err := dec.Submit(flat(surfaceCmd(recoveryHandle, recoveryHandle, format), framebufferCmd(0, recoveryHandle),
		clearCmd(4, [4]float32{0.2, 0.4, 0.6, 1})))
	if err != nil {
		t.Fatalf("after the refusal: clear the target: %v", err)
	}
	got, err := dec.Get(vtest.Transfer{Handle: recoveryHandle, Stride: 16, W: 4, H: 4, D: 1, Size: 64})
	if err != nil {
		t.Fatalf("after the refusal: read the target: %v", err)
	}
	if !pixels {
		return
	}
	want := []byte{51, 102, 153, 255}
	for p := range 16 {
		if !bytes.Equal(got[4*p:4*p+4], want) {
			t.Fatalf("after the refusal: pixel %d is % x, want % x", p, got[4*p:4*p+4], want)
		}
	}
}

// refusedStream is a scene with a request that the decoder refuses.
type refusedStream struct {
	// refusals are the requests that the decoder refuses when the stream goes on after each refusal. The
	// first one ends Serve on the decoder alone. A later one follows from the first.
	refusals []refusal
	// after returns pixel (x, y) of the read of the target at the end of the stream. The read comes after
	// the refusals, and it holds the result of the commands before the first refusal.
	after func(x, y int) [4]byte
	// repair returns the stream without the refused value. It is nil for a stream without such a variant.
	repair func(t *testing.T, client []byte) []byte
	// repaired is the reason that refuses the repaired stream. It is empty when that stream runs to its end.
	repaired string
}

// Colors of the reads of the refused scenes.
var (
	clearedBlack = [4]byte{0, 0, 0, 255}
	firstRed     = [4]byte{255, 0, 0, 255}
	pointGreen   = [4]byte{0, 255, 0, 255}
)

// uniformColor returns the picture with the color c in each pixel.
func uniformColor(c [4]byte) func(x, y int) [4]byte {
	return func(_, _ int) [4]byte { return c }
}

// replaceOnce returns the client bytes with the words on, which must occur once, replaced by off.
func replaceOnce(t *testing.T, client []byte, what string, on, off []uint32) []byte {
	t.Helper()
	old := wordsToBytes(on)
	if n := bytes.Count(client, old); n != 1 {
		t.Fatalf("the recording holds %d %s, want 1", n, what)
	}
	return bytes.Replace(client, old, wordsToBytes(off), 1)
}

// refusedStreams holds the refusal of each stream of the class classRefused. The request indexes and the
// command indexes come from the recordings.
var refusedStreams = map[string]refusedStream{
	// The scene has two stencil references, and a device has one. Each command before the first draw runs,
	// so the pbuffer holds its clear color. The same stream with the reference word 0x101 in place of
	// 0x201 runs to its end.
	"stencilref2": {
		refusals: []refusal{{22, "command 27 DRAW_VBO: the two stencil faces have the references 1 and 2"}},
		after:    uniformColor(clearedBlack),
		repair: func(t *testing.T, client []byte) []byte {
			return replaceOnce(t, client, "SET_STENCIL_REF commands of 0x201", stencilRefCmd(0x201), stencilRefCmd(0x101))
		},
	},
	// The decal scene. Its first draw fills the target with red. Its second draw has the polygon offset
	// and the depth test, and it is refused. The same stream with the offset bit off in RASTERIZER 0x9
	// runs to its end.
	"offset2": {
		refusals: []refusal{{6, "command 31 DRAW_VBO: polygon offset with the depth test is not supported"}},
		after:    uniformColor(firstRed),
		repair: func(t *testing.T, client []byte) []byte {
			return replaceOnce(t, client, "RASTERIZER 0x9 objects with S0 0x201000c2",
				[]uint32{0x9, 0x201000c2}, []uint32{0x9, 0x201000c2 &^ (1 << rsOffsetTriBit)})
		},
	},
	// The texture of the scene has the last level 6, and the decoder keeps one level, so RESOURCE_CREATE
	// is refused. The submit then clears the pbuffer and draws into another texture. It stops at the copy
	// into the refused texture, which is a command that the decoder does not have.
	"mipmap": {
		refusals: []refusal{
			{3, "resource 4: last level 6, want 0"},
			{7, "command 24 RESOURCE_COPY_REGION: not supported"},
		},
		after: uniformColor(clearedBlack),
	},
	// The scene of every vertex format. Its first attribute is GL_SHORT with 2 components, format 61,
	// which is not a vertex format of the decoder. The 33 resources and their data come before it.
	"vformats": {
		refusals: []refusal{{65, "command 19 CREATE_OBJECT: VERTEX_ELEMENTS handle 7: element 1 format 61 is not a vertex format"}},
		after:    uniformColor(clearedBlack),
	},
	// The points that read gl_PointCoord. The first draw has no sprite word and puts one green point at
	// (2, 2). The second draw is refused for the sprite word of its RASTERIZER. The same stream without
	// the sprite word is refused for the PCOORD input of the fragment shader.
	"pointcoord": {
		refusals: []refusal{{7, "command 29 DRAW_VBO: point sprite coordinate 0x100 is not supported"}},
		after: func(x, y int) [4]byte {
			if x == 2 && y == 2 {
				return pointGreen
			}
			return clearedBlack
		},
		repair: func(t *testing.T, client []byte) []byte {
			return replaceOnce(t, client, "RASTERIZER 0xa objects with the sprite word 0x100",
				[]uint32{0xa, 0x210000c2, 0x3f800000, 0x100}, []uint32{0xa, 0x210000c2, 0x3f800000, 0})
		},
		repaired: "IN semantic PCOORD is not supported",
	},
}

// run is the test of the refused stream at path on the device d.
func (r refusedStream) run(t *testing.T, d gpu3d.Device, path string) {
	t.Helper()
	r.replay(t, d, path, true)
}

// replay serves the stream at path on d three times. The decoder alone ends Serve with the first refusal.
// With a lenientBackend, the requests before each refusal and after it are served, and the decoder then
// serves new requests. The repaired stream runs to its end or is refused for its own reason. With pixels,
// the read at the end of the stream must hold the picture of the commands before the refusal.
func (r refusedStream) replay(t *testing.T, d gpu3d.Device, path string, pixels bool) {
	t.Helper()
	client, replies := splitRecording(t, path)
	if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), r.refusals[0].text) {
		t.Fatalf("Serve: error %v, want the text %q", err, r.refusals[0].text)
	}

	dec, got := replayLenient(t, d, client, r.refusals)
	verifySceneReplies(t, got, replies, d.AdapterName(), 1, func(t *testing.T, what string, _ int, got, _ []byte) {
		t.Helper()
		if pixels {
			wantImage(t, what+" after the refusal", got, textureSceneSide, r.after, 0)
		}
	})
	verifyRecovery(t, dec, pixels)

	if r.repair == nil {
		return
	}
	err := serveClient(d, r.repair(t, client))
	switch {
	case r.repaired == "" && err != nil:
		t.Fatalf("Serve of the repaired stream: %v", err)
	case r.repaired != "" && (err == nil || !strings.Contains(err.Error(), r.repaired)):
		t.Fatalf("Serve of the repaired stream: error %v, want the text %q", err, r.repaired)
	}
}

// probeRefusals are the requests of the probe that the decoder refuses. The probe was recorded with the
// capabilities of virgl_test_server, which are larger than those of the decoder. It creates textures with
// mipmaps and an array texture, puts their levels, and puts a depth texture. Its only submit stops at the
// first shader with TXL, before the first CLEAR, so no sampler object of the stream reaches the decoder.
var probeRefusals = []refusal{
	{2, "resource 3: last level 2, want 0"},
	{3, "resource 4: last level 2, want 0"},
	{4, "resource 5: last level 2, want 0"},
	{5, "resource 6: target 7 is not supported"},
	{9, "resource 3: unknown handle"}, {10, "resource 3: unknown handle"}, {11, "resource 3: unknown handle"},
	{12, "resource 4: unknown handle"}, {13, "resource 4: unknown handle"}, {14, "resource 4: unknown handle"},
	{15, "resource 5: unknown handle"}, {16, "resource 5: unknown handle"}, {17, "resource 5: unknown handle"},
	{18, "resource 6: unknown handle"},
	{19, "resource 7: depth record has no data to transfer"},
	{21, `command 15 CREATE_OBJECT: SHADER handle 10: parse: tgsi: line 13: unknown opcode "TXL"`},
}

// runProbe is the test of the probe on the device d. The probe is not a scene: each of its steps changes
// one field of a sampler state or of a sampler view, and TestSamplerFieldPositions decodes them without a
// device. Here the requests of the stream must be served or refused as probeRefusals says, and each
// sampler state of the stream must reach the device with the meaning of its fields.
func runProbe(t *testing.T, d gpu3d.Device, path string) {
	t.Run("requests", func(t *testing.T) { probeRequests(t, d, path, true) })
	t.Run("sampler states", func(t *testing.T) { probeSamplerStates(t, d, path) })
}

// probeRequests serves the probe on d with a lenientBackend. The decoder alone ends Serve with the first
// refusal. With pixels, the pixel read at the end must be zero: no CLEAR ran, and a new texture holds zero.
func probeRequests(t *testing.T, d gpu3d.Device, path string, pixels bool) {
	t.Helper()
	client, replies := splitRecording(t, path)
	if err := serveClient(d, client); err == nil || !strings.Contains(err.Error(), probeRefusals[0].text) {
		t.Fatalf("Serve: error %v, want the text %q", err, probeRefusals[0].text)
	}
	dec, got := replayLenient(t, d, client, probeRefusals)
	reads := 0
	for i, rec := range replies {
		if len(got) < len(rec) {
			t.Fatalf("reply %d: %d bytes left, want %d", i, len(got), len(rec))
		}
		reply := got[:len(rec)]
		got = got[len(rec):]
		switch len(rec) {
		case capsV1Reply, capsV2Reply:
			// The recording holds the capabilities of virgl_test_server, so only the size is compared.
		case busyReply:
			if !bytes.Equal(reply, rec) {
				t.Errorf("reply %d differs from the recording", i)
			}
		case transferReply:
			reads++
			if pixels && !bytes.Equal(reply, make([]byte, transferReply)) {
				t.Errorf("reply %d: pixel % x, want zero", i, reply)
			}
		default:
			t.Fatalf("reply %d: %d bytes, no reply of that size", i, len(rec))
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d bytes after the last recorded reply", len(got))
	}
	if reads != 1 {
		t.Fatalf("%d pixel replies, want 1", reads)
	}
	verifyRecovery(t, dec, pixels)
}

// probeTexels returns the 4 x 4 RGBA8 texture of the sampler states of the probe. Two texels next to each
// other differ by at most 48 in a channel, also across the edge of a repeat, so the weights of a linear
// filter of 8 bits give the value of probeLinear within linearTolerance.
func probeTexels() []byte {
	data := make([]byte, 64)
	for i := range 16 {
		copy(data[4*i:], []byte{byte(10 + 4*i), byte(200 - 4*i), byte(64 + 2*i), byte(100 + i)})
	}
	return data
}

// probeLinear returns pixel (x, y) of the 8 x 8 quad for a linear filter with the wrap repeat. The center
// of pixel x is at the texel coordinate x/2 - 0.25, so the pixel mixes two texels with the weights 0.25
// and 0.75 in each direction.
func probeLinear(data []byte, x, y int) [4]byte {
	texel := func(i, j, c int) float64 {
		return float64(data[4*(((j%4+4)%4)*4+(i%4+4)%4)+c])
	}
	s, u := (float64(x)+0.5)/2-0.5, (float64(y)+0.5)/2-0.5
	i, j := int(math.Floor(s)), int(math.Floor(u))
	fx, fy := s-float64(i), u-float64(j)
	var px [4]byte
	for c := range px {
		top := (1-fx)*texel(i, j, c) + fx*texel(i+1, j, c)
		bottom := (1-fx)*texel(i, j+1, c) + fx*texel(i+1, j+1, c)
		px[c] = byte(math.Round((1-fy)*top + fy*bottom))
	}
	return px
}

// borderPresets are the border colors of a device that has no free border color.
var borderPresets = [][4]float32{{0, 0, 0, 0}, {0, 0, 0, 1}, {1, 1, 1, 1}}

// presetBorders reports whether the device d has only the border colors of borderPresets. Metal and Vulkan
// have these three colors, and Direct3D 11 has each color. The device of the language MSL is the Metal
// device, and the device of the language SPIR-V is the Vulkan device.
func presetBorders(d gpu3d.Device) bool {
	lang := d.ShaderLanguage()
	return lang == gpu3d.ShaderMSL || lang == gpu3d.ShaderSPIRV
}

// refusesBorder reports whether the device d refuses the sampler s for its border color. A device of
// presetBorders reads the border color when the wrap of s or of t is the clamp to the border, and it
// refuses each color that is not a preset.
func refusesBorder(d gpu3d.Device, s gpu3d.SamplerDesc) bool {
	if !presetBorders(d) {
		return false
	}
	if s.WrapS != gpu3d.WrapClampToBorder && s.WrapT != gpu3d.WrapClampToBorder {
		return false
	}
	return !slices.Contains(borderPresets, s.Border)
}

// probeSamplerStates draws a textured quad with each SAMPLER_STATE of the probe on d. The words of the
// state are the words of the recording. The quad shows each texel of a 4 x 4 texture in 2 x 2 pixels,
// and the texture has one level. So a state with the mag filter nearest gives the texels exactly for each
// wrap, each min filter, each mip filter, each LOD value, and each compare mode of a color texture. The
// state with the mag filter linear gives the picture of probeLinear. A device without a free border color
// refuses the draw of the state with the border color (0.25, 0.5, 0.75, 1), and it stays usable.
func probeSamplerStates(t *testing.T, d gpu3d.Device, path string) {
	steps := probeSteps(t, path)
	order := make([]int, 0, len(steps))
	for step := range steps {
		order = append(order, step)
	}
	sort.Ints(order)
	data := probeTexels()
	states, linear, refused := 0, 0, 0
	for _, step := range order {
		for _, c := range steps[step] {
			if c.cmd != proto.CmdCreateObject || c.obj != proto.ObjectSamplerState {
				continue
			}
			states++
			state := decodeSamplerState(c.args)
			if err := state.validate(c.args[0]); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
			desc := state.desc()
			if desc.MagFilter == gpu3d.FilterLinear {
				linear++
			}
			if refusesBorder(d, desc) {
				refused++
			}
			t.Run(fmt.Sprintf("step %d", step), func(t *testing.T) {
				dec := newDecoder(d)
				t.Cleanup(dec.Close)
				err := dec.Submit(texturedSlotsCmds(t, dec, texFS, quadSlot{
					args: texArgs(4, proto.FormatR8G8B8A8Unorm, 4, 4), data: data,
					swizzle: identitySwizzleWord, state: c.args[1:],
				}))
				if refusesBorder(d, desc) {
					if err == nil {
						t.Fatalf("the device drew with the border color %v, want a refusal", desc.Border)
					}
					if lost := d.Lost(); lost != nil {
						t.Fatalf("the device is lost after the refusal: %v", lost)
					}
					verifyRecovery(t, dec, true)
					return
				}
				if err != nil {
					t.Fatalf("submit of %+v: %v", desc, err)
				}
				px := readScene(t, dec)
				if desc.MagFilter == gpu3d.FilterLinear {
					if desc.WrapS != gpu3d.WrapRepeat || desc.WrapT != gpu3d.WrapRepeat {
						t.Fatalf("the linear state has the wraps %d and %d, and probeLinear has the wrap repeat", desc.WrapS, desc.WrapT)
					}
					wantImage(t, "linear quad", px, 8, func(x, y int) [4]byte { return probeLinear(data, x, y) }, linearTolerance)
					return
				}
				wantImage(t, "nearest quad", px, 8, func(x, y int) [4]byte {
					return [4]byte(data[4*quadTexel(x, y):])
				}, 0)
			})
		}
	}
	// The probe has 16 sampler states. One has the mag filter linear, and one has a border color that is
	// not a preset.
	if states != 16 || linear != 1 {
		t.Errorf("the probe has %d sampler states, %d of them linear, want 16 and 1", states, linear)
	}
	wantRefused := 0
	if presetBorders(d) {
		wantRefused = 1
	}
	if refused != wantRefused {
		t.Errorf("%d states are refused for the border color, want %d", refused, wantRefused)
	}
}
