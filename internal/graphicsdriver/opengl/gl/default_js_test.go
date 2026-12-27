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

package gl_test

import (
	"fmt"
	"syscall/js"
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver/opengl/gl"
	"github.com/ironpark/ggfx/internal/recent"
)

// fakeWebGLContextSource creates an object that behaves like a WebGL context enough for the tests.
// getUniformLocation returns a new object for each call, as a real WebGL implementation does.
const fakeWebGLContextSource = `(() => {
  const state = {locationCount: 0, uniform1iCalls: []};
  const nop = function () { return null; };
  const ctx = {
    state: state,
    createProgram: function () { return {}; },
    isProgram: function (program) { return program !== null && program !== undefined; },
    getUniformLocation: function (program, name) {
      const location = {index: state.locationCount};
      state.locationCount++;
      return location;
    },
    uniform1i: function (location, v0) {
      state.uniform1iCalls.push(location === null || location === undefined ? -1 : location.index);
    },
  };
  return new Proxy(ctx, {
    get(target, prop) {
      if (prop in target) {
        return target[prop];
      }
      return nop;
    },
  });
})()`

func TestGetUniformLocationManyUniforms(t *testing.T) {
	v := js.Global().Call("eval", fakeWebGLContextSource)
	c, err := gl.NewDefaultContext(v)
	if err != nil {
		t.Fatal(err)
	}

	p := c.CreateProgram()

	const uniformCount = 100
	var locations []int32
	for i := range uniformCount {
		locations = append(locations, c.GetUniformLocation(p, fmt.Sprintf("U%d", i)))
	}
	for _, l := range locations {
		c.Uniform1i(l, 0)
	}

	calls := v.Get("state").Get("uniform1iCalls")
	if got, want := calls.Length(), uniformCount; got != want {
		t.Fatalf("calls.Length(): got: %d, want: %d", got, want)
	}
	for i := range uniformCount {
		if got, want := calls.Index(i).Int(), i; got != want {
			t.Errorf("uniform %d: got location index %d, want %d", i, got, want)
		}
	}
}

func TestGetUniformLocationMultiplePrograms(t *testing.T) {
	v := js.Global().Call("eval", fakeWebGLContextSource)
	c, err := gl.NewDefaultContext(v)
	if err != nil {
		t.Fatal(err)
	}

	const (
		programCount = 3
		uniformCount = 40
	)

	var programs []uint32
	var locations [][]int32
	for range programCount {
		p := c.CreateProgram()
		programs = append(programs, p)
		var ls []int32
		for j := range uniformCount {
			ls = append(ls, c.GetUniformLocation(p, fmt.Sprintf("U%d", j)))
		}
		locations = append(locations, ls)
	}

	// A location ID must be unique in the whole context.
	ids := map[int32]struct{}{}
	for _, ls := range locations {
		for _, l := range ls {
			if _, ok := ids[l]; ok {
				t.Errorf("duplicated location ID: %d", l)
			}
			ids[l] = struct{}{}
		}
	}

	if got, want := gl.UniformLocationCount(c), programCount*uniformCount; got != want {
		t.Errorf("gl.UniformLocationCount(c): got: %d, want: %d", got, want)
	}

	for i, p := range programs {
		c.DeleteProgram(p)
		if got, want := gl.UniformLocationCount(c), (programCount-i-1)*uniformCount; got != want {
			t.Errorf("gl.UniformLocationCount(c) after deleting the program %d: got: %d, want: %d", i, got, want)
		}
	}
}

func TestTmpArrayBufferTrimAndClose(t *testing.T) {
	v := js.Global().Call("eval", fakeWebGLContextSource)
	c, err := gl.NewDefaultContext(v)
	if err != nil {
		t.Fatal(err)
	}

	// Uploads exceeding the 4 MiB retention cap use a transient ArrayBuffer and do not grow
	// the retained scratch buffer permanently.
	big := make([]byte, 8<<20)
	c.BufferSubData(gl.ARRAY_BUFFER, 0, big)
	if got := gl.TmpArrayBufferByteLength(c); got > 4<<20 {
		t.Fatalf("TmpArrayBufferByteLength after 8 MiB upload = %d, want <= %d", got, 4<<20)
	}

	// Uploads within the cap grow the retained scratch buffer.
	med := make([]byte, 2<<20)
	c.BufferSubData(gl.ARRAY_BUFFER, 0, med)
	if got := gl.TmpArrayBufferByteLength(c); got != 2<<20 {
		t.Fatalf("TmpArrayBufferByteLength after 2 MiB upload = %d, want %d", got, 2<<20)
	}

	// Once the recent peak window elapses, a small upload auto-shrinks without manual Trim.
	recent.AdvanceBy(3 * recent.Window)
	small := make([]byte, 64)
	c.BufferSubData(gl.ARRAY_BUFFER, 0, small)
	if got := gl.TmpArrayBufferByteLength(c); got != 64 {
		t.Fatalf("TmpArrayBufferByteLength after auto-shrink = %d, want 64", got)
	}

	// Once the idle window elapses with no uploads, Trim releases the scratch ArrayBuffer completely.
	recent.AdvanceBy(3 * recent.Window)
	gl.TrimTmpArrayBuffer(c)
	if got := gl.TmpArrayBufferByteLength(c); got != 0 {
		t.Fatalf("TmpArrayBufferByteLength after idle Trim = %d, want 0", got)
	}

	// Subsequent upload reallocates cleanly, and Close releases it.
	c.BufferSubData(gl.ARRAY_BUFFER, 0, small)
	if got := gl.TmpArrayBufferByteLength(c); got < len(small) {
		t.Fatalf("TmpArrayBufferByteLength after post-Trim upload = %d, want >= %d", got, len(small))
	}
	gl.CloseTmpArrayBuffer(c)
	if got := gl.TmpArrayBufferByteLength(c); got != 0 {
		t.Fatalf("TmpArrayBufferByteLength after Close = %d, want 0", got)
	}
}

func TestCreateReturnsZeroOnNullOrUndefined(t *testing.T) {
	for _, retExpr := range []string{"null", "undefined"} {
		t.Run(retExpr, func(t *testing.T) {
			src := fmt.Sprintf(`(() => {
  const nop = function () { return %s; };
  const ctx = {
    getParameter: function (pname) { return null; },
  };
  return new Proxy(ctx, {
    get(target, prop) {
      if (prop in target) { return target[prop]; }
      return nop;
    },
  });
})()`, retExpr)
			v := js.Global().Call("eval", src)
			c, err := gl.NewDefaultContext(v)
			if err != nil {
				t.Fatal(err)
			}

			if id := c.CreateBuffer(); id != 0 {
				t.Errorf("CreateBuffer() = %d, want 0", id)
			}
			if id := c.CreateFramebuffer(); id != 0 {
				t.Errorf("CreateFramebuffer() = %d, want 0", id)
			}
			if id := c.CreateProgram(); id != 0 {
				t.Errorf("CreateProgram() = %d, want 0", id)
			}
			if id := c.CreateShader(gl.VERTEX_SHADER); id != 0 {
				t.Errorf("CreateShader() = %d, want 0", id)
			}
			if id := c.CreateTexture(); id != 0 {
				t.Errorf("CreateTexture() = %d, want 0", id)
			}
			if id := c.CreateVertexArray(); id != 0 {
				t.Errorf("CreateVertexArray() = %d, want 0", id)
			}
			if got := gl.TrackedObjectCount(c); got != 0 {
				t.Errorf("TrackedObjectCount = %d, want 0", got)
			}
			if fb := c.GetInteger(gl.FRAMEBUFFER_BINDING); fb != 0 {
				t.Errorf("GetInteger(FRAMEBUFFER_BINDING) = %d, want 0", fb)
			}
		})
	}
}

func TestGetIntegerMaxTextureSizeContextLoss(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retExpr string
		want    int
	}{
		{name: "null", retExpr: "null", want: 0},
		{name: "undefined", retExpr: "undefined", want: 0},
		{name: "number", retExpr: "4096", want: 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`(() => {
  const nop = function () { return null; };
  const ctx = {
    getParameter: function (pname) { return %s; },
  };
  return new Proxy(ctx, {
    get(target, prop) {
      if (prop in target) { return target[prop]; }
      return nop;
    },
  });
})()`, tc.retExpr)
			v := js.Global().Call("eval", src)
			c, err := gl.NewDefaultContext(v)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.GetInteger(gl.MAX_TEXTURE_SIZE); got != tc.want {
				t.Fatalf("GetInteger(MAX_TEXTURE_SIZE) = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGetIntegerUniformBufferOffsetAlignmentAndBindBufferRange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retExpr string
		want    int
	}{
		{name: "null_context_loss", retExpr: "null", want: 256},
		{name: "undefined_context_loss", retExpr: "undefined", want: 256},
		{name: "number", retExpr: "64", want: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`(() => {
  const state = {rangeCalls: []};
  const nop = function () { return null; };
  const ctx = {
    state: state,
    createBuffer: function () { return {tag: "ubo"}; },
    getParameter: function (pname) { return %s; },
    bindBufferRange: function (target, index, buf, offset, size) {
      state.rangeCalls.push([target, index, buf ? buf.tag : "", offset, size]);
    },
  };
  return new Proxy(ctx, {
    get(target, prop) {
      if (prop in target) { return target[prop]; }
      return nop;
    },
  });
})()`, tc.retExpr)
			v := js.Global().Call("eval", src)
			c, err := gl.NewDefaultContext(v)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.GetInteger(gl.UNIFORM_BUFFER_OFFSET_ALIGNMENT); got != tc.want {
				t.Fatalf("GetInteger(UNIFORM_BUFFER_OFFSET_ALIGNMENT) = %d, want %d", got, tc.want)
			}
			buf := c.CreateBuffer()
			c.BindBufferRange(gl.UNIFORM_BUFFER, 1, buf, 256, 64)
			calls := v.Get("state").Get("rangeCalls")
			if calls.Length() != 1 {
				t.Fatalf("bindBufferRange calls = %d, want 1", calls.Length())
			}
			call := calls.Index(0)
			if call.Index(0).Int() != gl.UNIFORM_BUFFER || call.Index(1).Int() != 1 || call.Index(2).String() != "ubo" || call.Index(3).Int() != 256 || call.Index(4).Int() != 64 {
				t.Fatalf("unexpected bindBufferRange args")
			}
		})
	}
}
