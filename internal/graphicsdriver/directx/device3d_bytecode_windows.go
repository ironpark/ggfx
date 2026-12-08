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

package directx

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"errors"
	"unsafe"
)

const (
	// maxBytecodeEntries is the largest number of compiled stages in the bytecode cache of a device.
	maxBytecodeEntries = 1024
	// maxBytecodeBytes is the largest sum of the bytecode lengths in the bytecode cache of a device. The
	// cache does not keep a bytecode that is longer than this bound.
	maxBytecodeBytes = 16 << 20
)

// bytecodeKey names one compiled stage: the target profile, the entry point, and the SHA-256 of the
// HLSL text. The key keeps no shader text.
type bytecodeKey struct {
	target string
	entry  string
	text   [sha256.Size]byte
}

// bytecodeEntry is one compiled stage of a bytecode cache.
type bytecodeEntry struct {
	key  bytecodeKey
	code []byte
}

// bytecodeCache keeps the bytecode of the stages that compiled on one device. It holds at most
// maxBytecodeEntries entries and maxBytecodeBytes of bytecode. An add past a bound removes the least
// recently used entries first. The cache owns a copy of each bytecode and keeps no Direct3D object, so
// it needs no release. Only the goroutine of the device uses it.
type bytecodeCache struct {
	entries map[bytecodeKey]*list.Element // the element of each key in the list order
	order   *list.List                    // the entries, the most recently used first
	bytes   int                           // the sum of the bytecode lengths of the entries
}

// newBytecodeCache returns an empty bytecode cache.
func newBytecodeCache() bytecodeCache {
	return bytecodeCache{entries: map[bytecodeKey]*list.Element{}, order: list.New()}
}

// get returns the bytecode of key and marks the entry as the most recently used one. The caller does not
// change the bytes.
func (c *bytecodeCache) get(key bytecodeKey) ([]byte, bool) {
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*bytecodeEntry).code, true
}

// add keeps code as the bytecode of key, which the cache does not hold. It first removes the least
// recently used entries until the new entry fits in both bounds. A code longer than maxBytecodeBytes is
// not kept, and it removes no entry.
func (c *bytecodeCache) add(key bytecodeKey, code []byte) {
	if len(code) > maxBytecodeBytes {
		return
	}
	for c.order.Len() >= maxBytecodeEntries || c.bytes+len(code) > maxBytecodeBytes {
		c.remove(c.order.Back())
	}
	c.entries[key] = c.order.PushFront(&bytecodeEntry{key: key, code: code})
	c.bytes += len(code)
}

// remove removes the entry of the element e.
func (c *bytecodeCache) remove(e *list.Element) {
	entry := c.order.Remove(e).(*bytecodeEntry)
	delete(c.entries, entry.key)
	c.bytes -= len(entry.code)
}

// reset removes every entry. Close of the device calls it.
func (c *bytecodeCache) reset() {
	clear(c.entries)
	c.order.Init()
	c.bytes = 0
}

// stageBytecode returns the bytecode of the entry point of the HLSL text src for the target. A known key
// gives the bytecode of the cache, and the compiler does not run. Another key compiles, and the cache
// keeps the bytecode. A failed compile is not kept, so the next call compiles again. The caller does not
// change the bytes.
func (d *Device3D) stageBytecode(src, entry, target string) ([]byte, error) {
	key := bytecodeKey{target: target, entry: entry, text: sha256.Sum256([]byte(src))}
	if code, ok := d.bytecode.get(key); ok {
		return code, nil
	}
	code, err := d.compile(src, entry, target)
	if err != nil {
		return nil, err
	}
	d.bytecode.add(key, code)
	return code, nil
}

// compileStage compiles the HLSL source of one stage and returns a copy of the bytecode of its entry
// point. It releases the blob of D3DCompile before it returns. The source name is empty, so the
// compiler text does not name a file or the working directory.
func compileStage(src, entry, target string) ([]byte, error) {
	blob, err := _D3DCompile([]byte(src), "", nil, nil, entry, target, shaderCompileFlags, 0)
	if err != nil {
		return nil, err
	}
	defer blob.Release()
	size := blob.GetBufferSize()
	if size == 0 {
		return nil, errors.New("directx: D3DCompile returned no bytecode")
	}
	return bytes.Clone(unsafe.Slice((*byte)(blob.GetBufferPointer()), size)), nil
}

// createVertexShader creates a vertex shader from the bytecode code, which is not empty.
func (d *Device3D) createVertexShader(code []byte) (*_ID3D11VertexShader, error) {
	return d.device.CreateVertexShader(unsafe.Pointer(unsafe.SliceData(code)), uintptr(len(code)), nil)
}

// createPixelShader creates a pixel shader from the bytecode code, which is not empty.
func (d *Device3D) createPixelShader(code []byte) (*_ID3D11PixelShader, error) {
	return d.device.CreatePixelShader(unsafe.Pointer(unsafe.SliceData(code)), uintptr(len(code)), nil)
}
