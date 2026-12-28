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
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// bindingMSL holds functions that read a resource that no draw binds.
const bindingMSL = `
#include <metal_stdlib>
using namespace metal;

struct FIn {
    float4 position [[position]];
    float3 col [[user(col)]];
};

struct BigTable {
    float4 entry[4097];
};

// big_fs reads 65552 bytes of constants, 16 above the limit of a draw.
fragment float4 big_fs(FIn in [[stage_in]], constant BigTable& c [[buffer(0)]]) {
    return c.entry[uint(in.position.x) + 4033u];
}

// slot16_fs reads the texture 16, one above the slots of a draw.
fragment float4 slot16_fs(FIn in [[stage_in]], texture2d<float> t [[texture(16)]], sampler s [[sampler(0)]]) {
    return t.sample(s, in.col.xy);
}
`

// countCompiles makes d count its compiles and returns the counter.
func countCompiles(d *DeviceMetal) *int {
	n := new(int)
	compile := d.compile
	d.compile = func(dev mtlDevice, src string) (mtlLibrary, *mtlError) {
		*n++
		return compile(dev, src)
	}
	return n
}

// uniqueMSL returns the text of testMSL with a comment that no other text of the process has.
func uniqueMSL(t *testing.T) string {
	return fmt.Sprintf("%s\n// %s %d\n", testMSL, t.Name(), time.Now().UnixNano())
}

// TestPipelineLibraryCache checks that a text compiles once on a device, whatever the number of its
// pipelines and of its entry points is.
func TestPipelineLibraryCache(t *testing.T) {
	d := newTestDevice(t)
	compiles := countCompiles(d)
	text := uniqueMSL(t)
	desc := drawPipelineDesc("draw_fs")
	desc.VertexSource, desc.FragmentSource = text, text
	for _, fs := range []string{"draw_fs", "alpha_fs", "bias_fs", "draw_fs"} {
		desc.FragmentEntry = fs
		mustPipeline(t, d, desc)
	}
	if *compiles != 1 {
		t.Errorf("four pipelines of one text compiled %d times, want 1", *compiles)
	}
	// Two texts for the two stages.
	desc.FragmentSource = uniqueMSL(t) + "// fragment\n"
	mustPipeline(t, d, desc)
	mustPipeline(t, d, desc)
	if *compiles != 2 {
		t.Errorf("a second text compiled %d times in all, want 2", *compiles)
	}
	if n := d.libraries.order.Len(); n != 2 || len(d.libraries.entries) != 2 {
		t.Errorf("the cache holds %d libraries, want 2", n)
	}

	// A second device has its own cache.
	other := newTestDevice(t)
	otherCompiles := countCompiles(other)
	mustPipeline(t, other, desc)
	if *otherCompiles != 2 || *compiles != 2 {
		t.Errorf("the second device compiled %d times and the first %d times, want 2 and 2", *otherCompiles, *compiles)
	}
}

// TestLibraryCacheLimit checks that the library cache holds at most maxLibraryEntries libraries and
// that it drops the least recently used one.
func TestLibraryCacheLimit(t *testing.T) {
	c := newLibraryCache()
	key := func(i int) textKey { return sha256.Sum256([]byte(fmt.Sprint(i))) }
	// The cache releases a library that it drops. The release of no object does nothing.
	for i := range maxLibraryEntries {
		c.add(key(i), mtlLibrary{})
	}
	if _, ok := c.get(key(0)); !ok {
		t.Fatal("the first library is missing from a cache at its limit")
	}
	// Key 0 is the most recently used one now, so key 1 leaves first.
	c.add(key(maxLibraryEntries), mtlLibrary{})
	if n := c.order.Len(); n != maxLibraryEntries || len(c.entries) != maxLibraryEntries {
		t.Fatalf("the cache holds %d libraries, want %d", n, maxLibraryEntries)
	}
	if _, ok := c.get(key(1)); ok {
		t.Error("the least recently used library is still in the cache")
	}
	for _, i := range []int{0, 2, maxLibraryEntries} {
		if _, ok := c.get(key(i)); !ok {
			t.Errorf("library %d is missing", i)
		}
	}
	c.remove(key(2))
	c.remove(key(2))
	if _, ok := c.get(key(2)); ok || c.order.Len() != maxLibraryEntries-1 {
		t.Error("remove left the library in the cache")
	}
	c.reset()
	if c.order.Len() != 0 || len(c.entries) != 0 {
		t.Error("reset left libraries in the cache")
	}
}

// TestPipelineCompileFailure checks the error of a text that does not compile, of a missing entry
// point, and of an entry point of the other stage, and that the device compiles a failed stage once.
func TestPipelineCompileFailure(t *testing.T) {
	d := newTestDevice(t)
	compiles := countCompiles(d)

	desc := drawPipelineDesc("broken_fs")
	desc.FragmentSource = brokenMSL
	var first string
	for i := range 3 {
		_, err := d.NewPipeline(desc)
		if err == nil || !strings.HasPrefix(err.Error(), "metal: fragment shader: ") {
			t.Fatalf("NewPipeline with a broken fragment shader: %v", err)
		}
		if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			t.Fatalf("the error of a broken shader wraps gpu3d.ErrCompilerUnavailable: %v", err)
		}
		if i == 0 {
			first = err.Error()
			t.Logf("compile error: %q", first)
		} else if err.Error() != first {
			t.Errorf("call %d returned %q, want the text of the first call", i, err)
		}
	}
	// The vertex text compiled once, and the broken text once.
	if *compiles != 2 {
		t.Errorf("three pipelines with a broken shader compiled %d times, want 2", *compiles)
	}

	desc = drawPipelineDesc("draw_fs")
	desc.VertexSource = brokenMSL
	_, err := d.NewPipeline(desc)
	if err == nil || !strings.HasPrefix(err.Error(), "metal: vertex shader: ") {
		t.Errorf("NewPipeline with a broken vertex shader: %v", err)
	}

	_, err = d.NewPipeline(drawPipelineDesc("missing_fs"))
	requireError(t, "missing entry point", err, `metal: fragment shader: metal: the shader text has no function "missing_fs"`)
	_, err = d.NewPipeline(pipelineDesc("missing_vs", "draw_fs"))
	requireError(t, "missing vertex entry point", err, `metal: vertex shader: metal: the shader text has no function "missing_vs"`)

	// A function of the other stage never reaches the link.
	_, err = d.NewPipeline(pipelineDesc("draw_fs", "draw_fs"))
	requireError(t, "fragment function as vertex function", err, `metal: vertex shader: metal: the function "draw_fs" is not an entry point of the stage`)
	_, err = d.NewPipeline(drawPipelineDesc("draw_vs"))
	requireError(t, "vertex function as fragment function", err, `metal: fragment shader: metal: the function "draw_vs" is not an entry point of the stage`)
	if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		t.Error("the error of a function of the other stage wraps gpu3d.ErrCompilerUnavailable")
	}
	// The record has an entry for each stage and each entry point, so the broken text compiled a second
	// time as the vertex text. A missing function and a function of the other stage compile nothing.
	if n := *compiles; n != 3 {
		t.Errorf("%d compiles in all, want 3", n)
	}
	// The text of the failed entry points still links with its other entry points.
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	mustDraw(t, d, f.call(3))
	requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)
}

// TestPipelineLinkFailure checks the error of two functions that compile and do not link, and of a
// function that reads a resource that no draw binds.
func TestPipelineLinkFailure(t *testing.T) {
	d := newTestDevice(t)
	desc := drawPipelineDesc("draw_fs")
	desc.Attributes = desc.Attributes[:1]
	_, err := d.NewPipeline(desc)
	requireError(t, "missing attribute", err, "metal: pipeline state: ")
	if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		t.Errorf("the error of a missing attribute wraps gpu3d.ErrCompilerUnavailable: %v", err)
	}
	t.Logf("link error: %v", err)

	bind := func(fs string) gpu3d.PipelineDesc {
		desc := drawPipelineDesc(fs)
		desc.FragmentSource = bindingMSL
		return desc
	}
	for _, c := range []struct {
		name string
		desc gpu3d.PipelineDesc
		want string
	}{
		{"constants above the limit", bind("big_fs"), "metal: the fragment function reads 65552 bytes of constants, the limit is 65536"},
		{"texture 16", bind("slot16_fs"), "metal: the fragment function reads texture 16, the limit is 15"},
		{"cube texture", drawPipelineDesc("cube_fs"), "metal: the fragment function reads texture 0 as the texture type"},
		{"second fragment buffer", drawPipelineDesc("two_buffers_fs"), "metal: the fragment function reads buffer 1, which no draw binds"},
		{"other vertex buffer", pipelineDesc("other_buffer_vs", "draw_fs"), "metal: the vertex function reads buffer 20, which no draw binds"},
	} {
		_, err := d.NewPipeline(c.desc)
		requireError(t, c.name, err, c.want)
	}
	// No failure of a link keeps a text from its next link.
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	mustDraw(t, d, f.call(3))
	requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)
}

// TestPipelineCompilerUnavailable makes the compiler fail, not the text. The error wraps
// gpu3d.ErrCompilerUnavailable, its text is limited, and the device compiles the text again at the
// next call.
func TestPipelineCompilerUnavailable(t *testing.T) {
	d := newTestDevice(t)
	compile := d.compile
	calls, fail := 0, true
	message := "Compiler encountered XPC_ERROR_CONNECTION_INTERRUPTED \x00\x1b[1m\xff " + strings.Repeat("é", 4096)
	d.compile = func(dev mtlDevice, src string) (mtlLibrary, *mtlError) {
		calls++
		if fail {
			return mtlLibrary{}, &mtlError{domain: mtlLibraryErrorDomain, code: mtlLibraryErrorCompileFailure, message: message}
		}
		return compile(dev, src)
	}
	text := uniqueMSL(t)
	desc := drawPipelineDesc("draw_fs")
	desc.VertexSource, desc.FragmentSource = text, text
	for i := range 2 {
		_, err := d.NewPipeline(desc)
		if !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			t.Fatalf("call %d: error %v, want one that wraps gpu3d.ErrCompilerUnavailable", i, err)
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "metal: vertex shader: metal: Compiler encountered XPC_ERROR_CONNECTION_INTERRUPTED [1m\uFFFD ") {
			t.Errorf("call %d: error %.100q", i, msg)
		}
		if len(msg) > maxErrorBytes || len(msg) < maxErrorBytes-2 || !utf8.ValidString(msg) {
			t.Errorf("call %d: the error has %d bytes, valid UTF-8: %t", i, len(msg), utf8.ValidString(msg))
		}
	}
	if calls != 2 {
		t.Errorf("two failed calls compiled %d times, want 2", calls)
	}
	if n := d.failures.order.Len(); n != 0 {
		t.Errorf("the record holds %d failures of the compiler", n)
	}
	fail = false
	mustPipeline(t, d, desc)
	if calls != 3 {
		t.Errorf("%d compiles after the compiler works again, want 3", calls)
	}

	// The compiler returns no library and no error.
	d.compile = func(mtlDevice, string) (mtlLibrary, *mtlError) { return mtlLibrary{}, nil }
	desc.VertexSource = uniqueMSL(t) + "// no library\n"
	if _, err := d.NewPipeline(desc); !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		t.Errorf("no library: error %v, want one that wraps gpu3d.ErrCompilerUnavailable", err)
	}
}

func TestCompilerUnavailable(t *testing.T) {
	for _, c := range []struct {
		err  mtlError
		want bool
	}{
		{mtlError{domain: mtlLibraryErrorDomain, code: mtlLibraryErrorInternal, message: "anything"}, true},
		{mtlError{domain: mtlLibraryErrorDomain, code: mtlLibraryErrorCompileFailure, message: "program_source:1:27: error: expected parameter declarator"}, false},
		{mtlError{domain: mtlLibraryErrorDomain, code: mtlLibraryErrorCompileFailure, message: "Compiler encountered XPC_ERROR_CONNECTION_INVALID (is the OS shutting down?)"}, true},
		{mtlError{domain: "AGXMetalG17X", code: 2, message: "Compiler encountered XPC_ERROR_CONNECTION_INTERRUPTED"}, true},
		{mtlError{domain: "CompilerError", code: 2, message: "Internal error during function compilation"}, true},
		{mtlError{domain: "CompilerError", code: 2, message: "Vertex attribute col(1) is missing from the vertex descriptor"}, false},
		{mtlError{domain: "CompilerError", code: 1, message: "Vertex function has input attributes but no vertex descriptor was set."}, false},
		{mtlError{domain: "AGXMetalG17X", code: 3, message: "fragment shader color output does not have enough components"}, false},
		// The name of an attribute of a shader is no failure of the service.
		{mtlError{domain: "CompilerError", code: 2, message: "Vertex attribute xpc_connection(1) is missing from the vertex descriptor"}, false},
	} {
		if got := compilerUnavailable(&c.err); got != c.want {
			t.Errorf("compilerUnavailable(%+v) = %t, want %t", c.err, got, c.want)
		}
		err := compileError(&c.err)
		if got := errors.Is(err, gpu3d.ErrCompilerUnavailable); got != c.want {
			t.Errorf("compileError(%+v) wraps gpu3d.ErrCompilerUnavailable: %t, want %t", c.err, got, c.want)
		}
		if !strings.Contains(err.Error(), c.err.message) {
			t.Errorf("compileError(%+v) = %q, which does not hold the message", c.err, err)
		}
	}
}

// TestFailureRecordLimit checks that the record of failed compiles holds at most maxFailureEntries
// entries of at most maxErrorBytes, and that it drops the least recently used one.
func TestFailureRecordLimit(t *testing.T) {
	r := newFailureRecord()
	key := func(i int) failureKey {
		return failureKey{entry: "main", text: sha256.Sum256([]byte(fmt.Sprint(i)))}
	}
	for i := range maxFailureEntries {
		r.add(key(i), fmt.Errorf("error %d %s", i, strings.Repeat("é", maxErrorBytes)))
	}
	err := r.get(key(0))
	if err == nil || !strings.HasPrefix(err.Error(), "error 0 ") {
		t.Fatalf("the first entry is %v", err)
	}
	if n := len(err.Error()); n > maxErrorBytes || n < maxErrorBytes-1 || !utf8.ValidString(err.Error()) {
		t.Errorf("the recorded text has %d bytes, valid UTF-8: %t", n, utf8.ValidString(err.Error()))
	}
	if r.get(key(0)) == err {
		t.Error("two reads of one entry return one error value")
	}
	r.add(key(maxFailureEntries), errors.New("last"))
	if n := r.order.Len(); n != maxFailureEntries || len(r.entries) != maxFailureEntries {
		t.Fatalf("the record holds %d entries, want %d", n, maxFailureEntries)
	}
	if r.get(key(1)) != nil {
		t.Error("the least recently used entry is still in the record")
	}
	if r.get(key(0)) == nil || r.get(key(maxFailureEntries)) == nil {
		t.Error("a recently used entry is missing")
	}
	if r.get(failureKey{entry: "other", text: key(0).text}) != nil {
		t.Error("another entry point of a text has the failure of the first one")
	}
	if r.get(failureKey{entry: "main", text: key(0).text, stage: mtlFunctionTypeFragment}) != nil {
		t.Error("another stage of an entry point has the failure of the first one")
	}
	r.reset()
	if r.order.Len() != 0 || len(r.entries) != 0 {
		t.Error("reset left entries in the record")
	}
}

// TestTextQuarantine checks that no device of the process links a text in the quarantine again, and
// that a full quarantine refuses every text.
func TestTextQuarantine(t *testing.T) {
	d := newTestDevice(t)
	compiles := countCompiles(d)
	text := uniqueMSL(t)
	desc := drawPipelineDesc("draw_fs")
	desc.VertexSource, desc.FragmentSource = text, text
	mustPipeline(t, d, desc)
	key := textKey(sha256.Sum256([]byte(text)))
	if _, ok := d.libraries.get(key); !ok {
		t.Fatal("the library of the text is not in the cache")
	}

	d.quarantineText(key)
	d.quarantineText(key)
	if _, ok := d.libraries.get(key); ok {
		t.Error("the library of a text in the quarantine is still in the cache")
	}
	for _, dev := range []*DeviceMetal{d, newTestDevice(t)} {
		_, err := dev.NewPipeline(desc)
		requireError(t, "text in the quarantine", err, "metal: vertex shader: metal: the compiler service failed for this shader text before")
		if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			t.Error("the error of a text in the quarantine wraps gpu3d.ErrCompilerUnavailable")
		}
	}
	if *compiles != 1 {
		t.Errorf("%d compiles, want 1: a text in the quarantine does not compile", *compiles)
	}
	// Another text links.
	mustPipeline(t, d, drawPipelineDesc("draw_fs"))

	// A quarantine of its own, so the test does not fill the one of the process.
	q := textQuarantine{texts: map[textKey]struct{}{}}
	for i := range maxQuarantineEntries {
		q.add(sha256.Sum256([]byte(fmt.Sprint(i))))
		q.add(sha256.Sum256([]byte(fmt.Sprint(i))))
	}
	if err := q.check(sha256.Sum256([]byte("0"))); err == nil || !strings.Contains(err.Error(), "for this shader text before") {
		t.Errorf("a text of the quarantine: %v", err)
	}
	if err := q.check(key); err != nil {
		t.Errorf("a text outside a quarantine at its limit: %v", err)
	}
	q.add(key)
	if len(q.texts) != maxQuarantineEntries {
		t.Errorf("the quarantine holds %d texts, the limit is %d", len(q.texts), maxQuarantineEntries)
	}
	for _, k := range []textKey{key, sha256.Sum256([]byte("another text"))} {
		if err := q.check(k); err == nil || !strings.Contains(err.Error(), "too many shader texts") {
			t.Errorf("a text after the quarantine is full: %v", err)
		}
	}
}

// TestPipelineClose checks that a closed pipeline draws no more, and that the draws that are encoded
// before its Close still run.
func TestPipelineClose(t *testing.T) {
	d := newTestDevice(t)
	f := newDrawFixture(t, d, drawPipelineDesc("draw_fs"))
	mustDraw(t, d, f.call(3))
	f.pipe.Close()
	f.pipe.Close()
	requireError(t, "draw with a closed pipeline", d.Draw(f.call(3)), "metal: DrawCall.Pipeline is not an open pipeline of this device")
	// The buffers and the target of the encoded draw close too.
	f.vb.Close()
	requireImage(t, "triangle", readAll(t, f.target), triangleWant(false), 2)

	for _, desc := range []gpu3d.PipelineDesc{
		{},
		{VertexSource: testMSL, FragmentSource: testMSL, VertexEntry: "draw_vs"},
	} {
		if _, err := d.NewPipeline(desc); err == nil {
			t.Errorf("NewPipeline(%+v) passed", desc)
		}
	}
}
