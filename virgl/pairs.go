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
	"weak"

	"github.com/ironpark/ggfx/virgl/internal/tgsi"
)

// Limits of the translated shader pairs. Each value is an inclusive bound. One pair has at most
// 2 * maxShaderBytes bytes of text, or 2 * maxSPIRVBytes bytes of SPIR-V modules, so each pair fits.
const (
	maxPairs       = maxFamilyPipelines // cached pairs of one family
	maxPairBytes   = 16 << 20           // bytes of shader text or modules of the cached pairs of one family
	maxSubmitPairs = 128                // pairs that one submit translates
)

// pairKey holds everything that translatePair reads, so an equal key gives an equal text. The weak pointers
// name the two shaders. They do not keep a shader alive after DESTROY_OBJECT, and they are never equal to a
// pointer to a later shader.
type pairKey struct {
	vs, fs weak.Pointer[tgsi.Shader]
	// input type of each IN register, InputFloat for a register that the vertex shader does not declare
	inputs [maxAttributeSlots]tgsi.InputType
	// swizzle of the view of each sampler unit, zero for a unit that the shader does not declare
	vsViews, fsViews [maxSamplerSlots]tgsi.Swizzle
}

// pairCache keeps the translated shader pairs of one family. The blend state, the cull face, the scissor, and
// the offsets of the vertex elements are a part of a pipeline, but not of its shader text. So a new pipeline
// often uses a pair that is translated. A pair of a destroyed shader stays until the cache is emptied.
type pairCache struct {
	pairs map[pairKey]shaderPair
	bytes int // bytes of shader text
}

// newPairCache returns an empty cache.
func newPairCache() pairCache {
	return pairCache{pairs: make(map[pairKey]shaderPair)}
}

// add keeps the pair p of a key that the cache does not hold. When the cache is full, it first drops
// entries whose shaders have been collected, and empties the remaining entries only if p still does not fit.
func (c *pairCache) add(key pairKey, p shaderPair) {
	n := len(p.vertexSource) + len(p.fragmentSource)
	if len(c.pairs) >= maxPairs || c.bytes+n > maxPairBytes {
		c.prune()
	}
	if len(c.pairs) >= maxPairs || c.bytes+n > maxPairBytes {
		clear(c.pairs)
		c.bytes = 0
	}
	c.pairs[key] = p
	c.bytes += n
}

// prune removes every entry whose vertex or fragment shader has been collected.
func (c *pairCache) prune() {
	for k, p := range c.pairs {
		if k.vs.Value() == nil || k.fs.Value() == nil {
			c.bytes -= len(p.vertexSource) + len(p.fragmentSource)
			delete(c.pairs, k)
		}
	}
}

// pairFor returns the translated pair of key, which names vs and fs. It translates a pair that the family does
// not hold, to the shader language of the device. A family has one device, so its pairs have one language. One
// translation can take 25 ms, and it stops the whole family for that time. So one submit has a limit on them.
// An error is not kept.
func (d *Decoder) pairFor(key pairKey, vs, fs *tgsi.Shader) (shaderPair, error) {
	if p, ok := d.fam.pairs.pairs[key]; ok {
		return p, nil
	}
	d.submitPairs++
	if d.submitPairs > maxSubmitPairs {
		return shaderPair{}, fmt.Errorf("virgl: submit has %d new shader pairs, the limit is %d", d.submitPairs, maxSubmitPairs)
	}
	p, err := translatePairFor(d.dev.ShaderLanguage(), vs, fs, key.inputs[:], key.vsViews[:], key.fsViews[:])
	if err != nil {
		return shaderPair{}, err
	}
	d.fam.pairs.add(key, p)
	return p, nil
}
