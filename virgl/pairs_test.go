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
	"fmt"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/gogpu/naga/ir"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
)

// verifyPairCache compares the count of bytes with the texts, and it verifies both limits.
func verifyPairCache(t *testing.T, c *pairCache) {
	t.Helper()
	n := 0
	for _, p := range c.pairs {
		n += len(p.vertexSource) + len(p.fragmentSource)
	}
	if c.bytes != n || n > maxPairBytes || len(c.pairs) > maxPairs {
		t.Fatalf("%d pairs count %d bytes and have %d, the limits are %d and %d", len(c.pairs), c.bytes, n, maxPairs, maxPairBytes)
	}
}

// TestPairCacheLimits adds more pairs than the cache can hold: small ones up to the limit of the count, and pairs
// of the largest size up to the limit of the bytes. A SPIR-V module has a higher limit than a text, so fewer
// pairs of the largest modules fit, and one such pair fits.
func TestPairCacheLimits(t *testing.T) {
	saved, savedSPIRV := nagaTranslate, nagaTranslateSPIRV
	t.Cleanup(func() { nagaTranslate, nagaTranslateSPIRV = saved, savedSPIRV })
	for _, c := range []struct {
		name string
		lang gpu3d.ShaderLanguage
		text int // bytes of the shader text or of the module of one stage
		most int // pairs that fit
	}{
		{"small texts", gpu3d.ShaderHLSL, 10, maxPairs},
		{"largest texts", gpu3d.ShaderHLSL, maxShaderBytes, maxPairBytes / (2 * maxShaderBytes)},
		{"largest modules", gpu3d.ShaderSPIRV, maxSPIRVBytes, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			hlsl := strings.Repeat("x", c.text)
			nagaTranslate = func(_ string, _ ir.ShaderStage, entry string) (string, map[string]string, error) {
				return hlsl, map[string]string{entry: entry}, nil
			}
			nagaTranslateSPIRV = func(_ string, _ ir.ShaderStage, entry string) (string, map[string]string, error) {
				return fakeModule(c.text), map[string]string{entry: entry}, nil
			}
			dec, dev := newFakeDecoder(t)
			dev.lang = c.lang
			cache := &dec.fam.pairs
			fs := mustParseShader(t, drawFS)
			var shaders []*tgsi.Shader // keeps the shaders alive, as their objects do
			for i := range c.most + 2 {
				vs := mustParseShader(t, drawVS)
				shaders = append(shaders, vs)
				dec.submitPairs = 0
				if _, err := dec.pairFor(pairKey{vs: weak.Make(vs), fs: weak.Make(fs)}, vs, fs); err != nil {
					t.Fatal(err)
				}
				verifyPairCache(t, cache)
				if want := i%c.most + 1; len(cache.pairs) != want {
					t.Fatalf("%d pairs after %d translations, want %d", len(cache.pairs), i+1, want)
				}
			}
			runtime.KeepAlive(shaders)
		})
	}
}

// TestSubmitPairLimit draws with one shader pair more than one submit can translate. The next submit starts its
// count at zero, and a pair that is translated does not count.
func TestSubmitPairLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	var words []uint32
	for i := range uint32(maxSubmitPairs + 1) {
		mustSubmit(t, dec, shaderCmd(200+i, proto.StageVertex, drawVS))
		words = append(words, flat(bindStageCmd(200+i, proto.StageVertex), plainDraw(3))...)
	}
	wantCommandErr(t, dec.Submit(words), 2*maxSubmitPairs+1, "DRAW_VBO", "submit has 129 new shader pairs, the limit is 128")
	wantCounts(t, dev, maxSubmitPairs, maxSubmitPairs)
	mustSubmit(t, dec, words)
	wantCounts(t, dev, maxSubmitPairs+1, 2*maxSubmitPairs+1)

	// Another blend state needs a new pipeline for each cached pair. The last draw needs a new pair.
	mustSubmit(t, dec, flat(blendCmd(100, 0, blendTarget(true, 2, 0x12, 1)), shaderCmd(400, proto.StageVertex, drawVS)))
	mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectBlend, 100), words, bindStageCmd(400, proto.StageVertex), plainDraw(3)))
	wantCounts(t, dev, 2*maxSubmitPairs+3, 3*maxSubmitPairs+3)
}

// TestPairCacheKey changes each part of the key. A changed key must not give the pair of another key.
func TestPairCacheKey(t *testing.T) {
	const sampledFS = `FRAG
DCL IN[0], GENERIC[0], PERSPECTIVE
DCL OUT[0], COLOR
DCL SAMP[0]
DCL SVIEW[0], 2D, FLOAT
  0: TEX OUT[0], IN[0], SAMP[0], 2D
  1: END
`
	dec, _ := newFakeDecoder(t)
	cache := &dec.fam.pairs
	vs, otherVS := mustParseShader(t, texVS), mustParseShader(t, texVS)
	fs, otherFS := mustParseShader(t, sampledFS), mustParseShader(t, sampledFS)
	base := pairKey{vs: weak.Make(vs), fs: weak.Make(fs)}
	inputs, vertexView, fragmentView := base, base, base
	inputs.inputs[1] = tgsi.InputUint
	vertexView.vsViews[0] = tgsi.Swizzle{2, 1, 0, 3}
	fragmentView.fsViews[0] = tgsi.Swizzle{2, 1, 0, 3}
	var first string
	for _, c := range []struct {
		name   string
		key    pairKey
		vs, fs *tgsi.Shader
		same   bool // the text equals the text of the base key
	}{
		{"base", base, vs, fs, true},
		{"vertex shader", pairKey{vs: weak.Make(otherVS), fs: base.fs}, otherVS, fs, true},
		{"fragment shader", pairKey{vs: base.vs, fs: weak.Make(otherFS)}, vs, otherFS, true},
		{"input type", inputs, vs, fs, false},
		{"swizzle of a vertex view", vertexView, vs, fs, false},
		{"swizzle of a fragment view", fragmentView, vs, fs, false},
	} {
		n := len(cache.pairs)
		p, err := dec.pairFor(c.key, c.vs, c.fs)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(cache.pairs) != n+1 {
			t.Errorf("%s: the cache gave the pair of another key", c.name)
		}
		text := fmt.Sprint(p)
		if first == "" {
			first = text
		}
		if same := text == first; same != c.same {
			t.Errorf("%s: the text equals the text of the base key: %v, want %v", c.name, same, c.same)
		}
	}
	verifyPairCache(t, cache)
}

// TestPairCacheError verifies that a pair that does not translate is not kept.
func TestPairCacheError(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	cache := &dec.fam.pairs
	fs := mustParseShader(t, drawFS)
	if _, err := dec.pairFor(pairKey{vs: weak.Make(fs), fs: weak.Make(fs)}, fs, fs); err == nil {
		t.Fatal("a fragment shader in the vertex stage gave no error")
	}
	if len(cache.pairs) != 0 || cache.bytes != 0 {
		t.Fatalf("the cache holds %d pairs and %d bytes after an error, want none", len(cache.pairs), cache.bytes)
	}
}

// TestPairCachePrunesDeadBeforeClearingLive verifies that overflowing the pair cache drops entries of
// collected shaders first and keeps live pairs when enough room is freed.
func TestPairCachePrunesDeadBeforeClearingLive(t *testing.T) {
	dec, _ := newFakeDecoder(t)
	cache := &dec.fam.pairs
	fs := mustParseShader(t, drawFS)

	// Keep the first half alive; let the second half become unreachable and be collected.
	const liveCount = 16
	live := make([]*tgsi.Shader, liveCount)
	liveKeys := make([]pairKey, liveCount)
	for i := range liveCount {
		vs := mustParseShader(t, drawVS)
		live[i] = vs
		k := pairKey{vs: weak.Make(vs), fs: weak.Make(fs)}
		liveKeys[i] = k
		cache.add(k, shaderPair{vertexSource: "v", fragmentSource: "f"})
	}
	for range maxPairs - liveCount {
		vs := mustParseShader(t, drawVS)
		cache.add(pairKey{vs: weak.Make(vs), fs: weak.Make(fs)}, shaderPair{vertexSource: "v", fragmentSource: "f"})
	}
	if len(cache.pairs) != maxPairs {
		t.Fatalf("filled cache holds %d pairs, want %d", len(cache.pairs), maxPairs)
	}

	// Collect the unreachable shaders so their weak pointers become nil.
	for range 5 {
		runtime.GC()
	}

	extraVS := mustParseShader(t, drawVS)
	extraKey := pairKey{vs: weak.Make(extraVS), fs: weak.Make(fs)}
	cache.add(extraKey, shaderPair{vertexSource: "vv", fragmentSource: "ff"})
	verifyPairCache(t, cache)

	for i, k := range liveKeys {
		if _, ok := cache.pairs[k]; !ok {
			t.Fatalf("live pair %d was evicted even though dead entries could be pruned", i)
		}
	}
	if _, ok := cache.pairs[extraKey]; !ok {
		t.Fatal("newly added pair missing after prune")
	}
	if len(cache.pairs) >= maxPairs {
		t.Fatalf("dead entries were not pruned: len(cache.pairs) = %d", len(cache.pairs))
	}
	runtime.KeepAlive(live)
	runtime.KeepAlive(extraVS)
	runtime.KeepAlive(fs)
}

// TestSubmitPipelineLimit verifies that one Submit caps new pipeline creations even when every draw
// hits the translated pair cache.
func TestSubmitPipelineLimit(t *testing.T) {
	dec, dev := newDrawFixture(t, "")
	const n = maxSubmitPipelines + 1
	// Create n distinct vertex element layouts (all offsets < 2048) sharing one shader pair.
	var words []uint32
	for i := range n {
		h := uint32(100 + i)
		mustSubmit(t, dec, vertexElementsCmd(h,
			[4]uint32{uint32(4 * (i % 256)), 0, 0, proto.FormatR32G32Float},
			[4]uint32{uint32(8 + 4*(i/256)), 0, 0, proto.FormatR32G32B32A32Float}))
		words = append(words, flat(bindObjCmd(proto.ObjectVertexElements, h), plainDraw(3))...)
	}
	wantCommandErr(t, dec.Submit(words), 2*maxSubmitPipelines+1, "DRAW_VBO",
		fmt.Sprintf("submit has %d new pipelines, the limit is %d", maxSubmitPipelines+1, maxSubmitPipelines))
	wantCounts(t, dev, maxSubmitPipelines, maxSubmitPipelines)

	// The next Submit starts its pipeline count at zero.
	mustSubmit(t, dec, flat(bindObjCmd(proto.ObjectVertexElements, uint32(100+maxSubmitPipelines)), plainDraw(3)))
	wantCounts(t, dev, maxSubmitPipelines+1, maxSubmitPipelines+1)
}
