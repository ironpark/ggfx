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

package d3d11

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxBytecodeEntries is the largest number of compiled stages in the bytecode cache of a device.
	// Sized to hold both stages of every pair in a full family pairCache (2 * 1024).
	maxBytecodeEntries = 2048
	// maxBytecodeBytes is the largest sum of the bytecode lengths in the bytecode cache of a device. The
	// cache does not keep a bytecode that is longer than this bound.
	maxBytecodeBytes = 16 << 20
	// maxFailedCompiles is the largest number of entries in the record of failed compiles of a device.
	maxFailedCompiles = 256
	// maxFailedCompileBytes is the largest error text that the record keeps for one failed compile, in
	// bytes. The record keeps the start of a longer text.
	maxFailedCompileBytes = 4 << 10
	// internalCompilerError is the part of the text of D3DCompile that names a fault of the compiler. The
	// compiler gives it when its own validator refuses the output of its optimizer.
	internalCompilerError = "Internal Compiler Error"
)

// shaderCompileFlags are the flags of the first compile of a stage.
const shaderCompileFlags = uint32(_D3DCOMPILE_OPTIMIZATION_LEVEL3)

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
// recently used entries first. The cache owns the bytes of each bytecode and keeps no Direct3D object, so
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
// not kept, and it removes no entry. The caller does not change the bytes after the call.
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

// failedCompile is one entry of a failure record: the key of a stage and the error text of its compile.
type failedCompile struct {
	key  bytecodeKey
	text string
}

// failureRecord keeps the error text of each pipeline stage that failed to compile on one device, under
// the key of the bytecode cache. It holds at most maxFailedCompiles entries and the first
// maxFailedCompileBytes of each text. An add to a full record removes the least recently used entry
// first. The record keeps no Direct3D object, so it needs no release. Only the goroutine of the device
// uses it.
type failureRecord struct {
	entries map[bytecodeKey]*list.Element // the element of each key in the list order
	order   *list.List                    // the entries, the most recently used first
}

// newFailureRecord returns an empty failure record.
func newFailureRecord() failureRecord {
	return failureRecord{entries: map[bytecodeKey]*list.Element{}, order: list.New()}
}

// get returns a new error with the recorded text of key, and marks the entry as the most recently used
// one. It returns nil when the record does not hold key.
func (r *failureRecord) get(key bytecodeKey) error {
	e, ok := r.entries[key]
	if !ok {
		return nil
	}
	r.order.MoveToFront(e)
	return errors.New(e.Value.(*failedCompile).text)
}

// add keeps the first maxFailedCompileBytes of the text of err under key, which the record does not
// hold. When the record is full, it first removes the least recently used entry.
func (r *failureRecord) add(key bytecodeKey, err error) {
	if r.order.Len() >= maxFailedCompiles {
		last := r.order.Remove(r.order.Back()).(*failedCompile)
		delete(r.entries, last.key)
	}
	text := truncateUTF8(err.Error(), maxFailedCompileBytes)
	r.entries[key] = r.order.PushFront(&failedCompile{key: key, text: text})
}

// reset removes every entry. Close of the device calls it.
func (r *failureRecord) reset() {
	clear(r.entries)
	r.order.Init()
}

// truncateUTF8 returns the start of s with at most n bytes. The cut keeps whole UTF-8 characters. The start
// of a longer text is a copy, so it does not keep the memory of s alive.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// stageBytecode returns the bytecode of the entry point of the HLSL text src of a pipeline for the
// target. The text comes from the guest. The failure record of the device holds the error of each text
// that failed to compile. So a known bad text gets a new error with the recorded text, and it does not
// compile again. The caller does not change the bytes.
func (d *Device3D) stageBytecode(src, entry, target string) ([]byte, error) {
	return d.bytecodeOf(src, entry, target, &d.failures)
}

// builtinBytecode returns the bytecode of the entry point of the HLSL text src of a built-in draw for
// the target. The device does not record a failed compile of a built-in stage. A failure of the
// compiler can pass, and the built-in draws must work again after it. The caller does not change the
// bytes.
func (d *Device3D) builtinBytecode(src, entry, target string) ([]byte, error) {
	return d.bytecodeOf(src, entry, target, nil)
}

// bytecodeOf returns the bytecode of the entry point of src for the target. A key in the bytecode cache
// gives its bytecode, and the compiler does not run. With a record, a key in the record gives a new
// error with the recorded text. Each other key compiles, and the cache keeps the bytecode of a compile.
// The record keeps the error of a failed compile. It does not keep an error that wraps
// gpu3d.ErrCompilerUnavailable, because that error is a failure of the compiler, not of the text. The
// bytecode is a copy, because the compiler can use its buffer again for the next stage.
func (d *Device3D) bytecodeOf(src, entry, target string, record *failureRecord) ([]byte, error) {
	key := bytecodeKey{target: target, entry: entry, text: sha256.Sum256([]byte(src))}
	if code, ok := d.bytecode.get(key); ok {
		return code, nil
	}
	if record != nil {
		if err := record.get(key); err != nil {
			return nil, err
		}
	}
	code, err := d.compile(src, entry, target)
	if err == nil && len(code) == 0 {
		err = fmt.Errorf("d3d11: the compiler returned no bytecode: %w", gpu3d.ErrCompilerUnavailable)
	}
	if err != nil {
		if record != nil && !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			record.add(key, err)
		}
		return nil, err
	}
	code = bytes.Clone(code)
	d.bytecode.add(key, code)
	return code, nil
}

// CompileStage compiles the HLSL text src of one stage in the calling process, as a device without the
// option Compile does. It returns a copy of the bytecode of the entry point for the target profile. A
// compiler process calls it for a device with the option Compile.
func CompileStage(src, entry, target string) ([]byte, error) {
	return withPlainCompile(func(flags uint32) ([]byte, error) {
		return compileStageWith(src, entry, target, flags)
	})
}

// withPlainCompile calls compile with shaderCompileFlags. When the optimizer makes output that the compiler
// itself refuses, withPlainCompile calls compile one more time without optimization. When that call also
// fails, the first error returns. Another error gives no second call, because it does not depend on the optimizer.
func withPlainCompile(compile func(flags uint32) ([]byte, error)) ([]byte, error) {
	code, err := compile(shaderCompileFlags)
	if err == nil || !strings.Contains(err.Error(), internalCompilerError) {
		return code, err
	}
	if code, plainErr := compile(uint32(_D3DCOMPILE_SKIP_OPTIMIZATION)); plainErr == nil {
		return code, nil
	}
	return nil, err
}

// compileStageWith compiles the HLSL source of one stage with flags. It releases the blob of D3DCompile
// before it returns. The source name is empty, so the compiler text does not name a file or the working
// directory.
func compileStageWith(src, entry, target string, flags uint32) ([]byte, error) {
	blob, err := _D3DCompile([]byte(src), "", nil, nil, entry, target, flags, 0)
	if err != nil {
		return nil, err
	}
	defer blob.Release()
	size := blob.GetBufferSize()
	if size == 0 {
		return nil, errors.New("d3d11: D3DCompile returned no bytecode")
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
