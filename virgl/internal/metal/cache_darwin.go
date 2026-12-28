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
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/ebitengine/purego/objc"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

const (
	// maxLibraryEntries is the largest number of compiled texts in the library cache of a device. It
	// holds both stages of every pair of a full pair cache of a family, 2 * 1024.
	maxLibraryEntries = 2048
	// maxFailureEntries is the largest number of entries in the record of failed compiles of a device.
	maxFailureEntries = 256
	// maxErrorBytes is the largest length of an error of NewPipeline and of Lost, and of the text that
	// the record keeps for one failed compile, in bytes.
	maxErrorBytes = 4096
	// maxQuarantineEntries is the largest number of texts in the quarantine of the process, see
	// textQuarantine.
	maxQuarantineEntries = 1024
)

// textKey is the SHA-256 of a shader text. A cache keeps the key and not the text.
type textKey [sha256.Size]byte

// libraryEntry is one compiled text of a library cache.
type libraryEntry struct {
	key textKey
	lib mtlLibrary
}

// libraryCache keeps the MTLLibrary of each text that compiled on one device, under the SHA-256 of the
// text. It holds at most maxLibraryEntries libraries, and an add to a full cache releases the least
// recently used one first. The cache owns one reference to each library. A pipeline state keeps the
// functions that it links alive, so a library can leave the cache while a pipeline of it is open. Only
// the goroutine of the device uses the cache.
type libraryCache struct {
	entries map[textKey]*list.Element // the element of each key in the list order
	order   *list.List                // the entries, the most recently used first
}

// newLibraryCache returns an empty library cache.
func newLibraryCache() libraryCache {
	return libraryCache{entries: map[textKey]*list.Element{}, order: list.New()}
}

// get returns the library of key and marks the entry as the most recently used one. The cache keeps its
// reference, so the caller does not release the library.
func (c *libraryCache) get(key textKey) (mtlLibrary, bool) {
	e, ok := c.entries[key]
	if !ok {
		return mtlLibrary{}, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*libraryEntry).lib, true
}

// add keeps lib as the library of key, which the cache does not hold, and takes the reference of the
// caller. A full cache releases its least recently used library first.
func (c *libraryCache) add(key textKey, lib mtlLibrary) {
	for c.order.Len() >= maxLibraryEntries {
		c.remove(c.order.Back().Value.(*libraryEntry).key)
	}
	c.entries[key] = c.order.PushFront(&libraryEntry{key: key, lib: lib})
}

// remove releases the library of key, if the cache holds one.
func (c *libraryCache) remove(key textKey) {
	e, ok := c.entries[key]
	if !ok {
		return
	}
	c.order.Remove(e).(*libraryEntry).lib.release()
	delete(c.entries, key)
}

// reset releases every library. Close of the device calls it.
func (c *libraryCache) reset() {
	for e := c.order.Front(); e != nil; e = e.Next() {
		e.Value.(*libraryEntry).lib.release()
	}
	clear(c.entries)
	c.order.Init()
}

// failureKey names one stage that failed: the entry point, the SHA-256 of the text, and the stage as
// the MTLFunctionType. A function that is no entry point of one stage can be one of the other stage.
type failureKey struct {
	entry string
	text  textKey
	stage uintptr
}

// failedCompile is one entry of a failure record: the key of a stage and the error text of its compile.
type failedCompile struct {
	key  failureKey
	text string
}

// failureRecord keeps the error text of each pipeline stage that failed to compile on one device. It
// holds at most maxFailureEntries entries and the first maxErrorBytes of each text. An add to a full
// record removes the least recently used entry first. Only the goroutine of the device uses it.
type failureRecord struct {
	entries map[failureKey]*list.Element // the element of each key in the list order
	order   *list.List                   // the entries, the most recently used first
}

// newFailureRecord returns an empty failure record.
func newFailureRecord() failureRecord {
	return failureRecord{entries: map[failureKey]*list.Element{}, order: list.New()}
}

// get returns a new error with the recorded text of key, and marks the entry as the most recently used
// one. It returns nil when the record does not hold key.
func (r *failureRecord) get(key failureKey) error {
	e, ok := r.entries[key]
	if !ok {
		return nil
	}
	r.order.MoveToFront(e)
	return errors.New(e.Value.(*failedCompile).text)
}

// add keeps the first maxErrorBytes of the text of err under key, which the record does not hold. When
// the record is full, it first removes the least recently used entry.
func (r *failureRecord) add(key failureKey, err error) {
	if r.order.Len() >= maxFailureEntries {
		last := r.order.Remove(r.order.Back()).(*failedCompile)
		delete(r.entries, last.key)
	}
	text := truncateUTF8(err.Error(), maxErrorBytes)
	r.entries[key] = r.order.PushFront(&failedCompile{key: key, text: text})
}

// reset removes every entry. Close of the device calls it.
func (r *failureRecord) reset() {
	clear(r.entries)
	r.order.Init()
}

// truncateUTF8 returns the start of s with at most n bytes. The cut keeps whole UTF-8 characters. The
// start of a longer text is a copy, so it does not keep the memory of s alive.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// limitText returns s as valid UTF-8 without a control character except newline and tab, and with at
// most maxErrorBytes. The cut keeps whole UTF-8 characters.
func limitText(s string) string {
	return truncateUTF8(strings.Map(keepErrorRune, strings.ToValidUTF8(s, "\uFFFD")), maxErrorBytes)
}

// keepErrorRune returns r, or -1 to drop it, when r is a control character other than newline and tab.
func keepErrorRune(r rune) rune {
	if unicode.IsControl(r) && r != '\n' && r != '\t' {
		return -1
	}
	return r
}

// limitedError is an error with a limited text. Its cause is gpu3d.ErrCompilerUnavailable for a failure
// of the compiler, and nil for another error. It does not hold the error with the complete text.
type limitedError struct {
	text  string
	cause error
}

// Error returns the limited text.
func (e *limitedError) Error() string { return e.text }

// Unwrap returns the cause, or nil.
func (e *limitedError) Unwrap() error { return e.cause }

// limitError returns an error whose text is limitText of the text of err. The error wraps
// gpu3d.ErrCompilerUnavailable when err does, and no other error.
func limitError(err error) error {
	limited := &limitedError{text: limitText(err.Error())}
	if errors.Is(err, gpu3d.ErrCompilerUnavailable) {
		limited.cause = gpu3d.ErrCompilerUnavailable
	}
	return limited
}

// serviceFailureTexts are the parts of an error text of Metal that name a failure of the compiler
// service, not of a shader. The service is the process MTLCompilerService, which Metal reaches over XPC,
// and its loss gives a text such as "Compiler encountered XPC_ERROR_CONNECTION_INTERRUPTED". The texts
// are in lower case. Each one has an underscore or a space, so the name of a function or of an
// attribute of a shader, which an error of the shader can quote, does not match.
var serviceFailureTexts = []string{
	"xpc_error_",
	"internal error",
	"internal compiler error",
	"compiler service",
}

// compilerUnavailable reports whether the error e of a compile or of a link is a failure of the compiler
// and not of the shader text: the code mtlLibraryErrorInternal of a library, or a text that names the
// compiler service. Metal gives the link errors of a pipeline state in domains of the GPU driver, so
// only their text tells the two kinds apart.
func compilerUnavailable(e *mtlError) bool {
	if e.domain == mtlLibraryErrorDomain && e.code == mtlLibraryErrorInternal {
		return true
	}
	text := strings.ToLower(e.message)
	for _, part := range serviceFailureTexts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

// compileError returns the error of a failed compile or link e. It wraps gpu3d.ErrCompilerUnavailable
// when the compiler failed, not the text.
func compileError(e *mtlError) error {
	if compilerUnavailable(e) {
		return fmt.Errorf("%w: %w", e, gpu3d.ErrCompilerUnavailable)
	}
	return e
}

// MTLFunctionType of a function: the stage that it is an entry point of.
const (
	mtlFunctionTypeVertex   = 1
	mtlFunctionTypeFragment = 2
)

var selFunctionType = objc.RegisterName("functionType")

// compileLibrary is mtlDevice.newLibraryWithSource with the options of every text of the package: no
// fast math, and invariant positions. A test replaces it on one device to count the compiles and to
// return an error of the compiler.
func compileLibrary(dev mtlDevice, src string) (mtlLibrary, *mtlError) {
	return dev.newLibraryWithSource(src, true, true)
}

// libraryOf returns the library of the text src, which the library cache owns. A text in the cache does
// not compile again.
func (d *DeviceMetal) libraryOf(src string, key textKey) (mtlLibrary, error) {
	if lib, ok := d.libraries.get(key); ok {
		return lib, nil
	}
	lib, merr := d.compile(d.dev, src)
	if merr != nil {
		return mtlLibrary{}, compileError(merr)
	}
	if lib.id == 0 {
		return mtlLibrary{}, fmt.Errorf("metal: the compiler returned no library: %w", gpu3d.ErrCompilerUnavailable)
	}
	d.libraries.add(key, lib)
	return lib, nil
}

// stageFunction returns the entry point entry of the text src for the stage functionType, which the
// caller releases. Text is the SHA-256 of src. A text in the library cache does not compile again. With
// a record, a stage in the record gives a new error with the recorded text, and the record keeps the
// error of a stage that fails. It does not keep an error that wraps gpu3d.ErrCompilerUnavailable,
// because that error is a failure of the compiler, not of the text. A built-in draw passes no record:
// its text is correct, so each of its failures can pass.
func (d *DeviceMetal) stageFunction(src string, text textKey, entry string, functionType uintptr, record *failureRecord) (mtlFunction, error) {
	key := failureKey{entry: entry, text: text, stage: functionType}
	if record != nil {
		if err := record.get(key); err != nil {
			return mtlFunction{}, err
		}
	}
	fn, err := d.newStageFunction(src, key)
	if err != nil {
		if record != nil && !errors.Is(err, gpu3d.ErrCompilerUnavailable) {
			record.add(key, err)
		}
		return mtlFunction{}, err
	}
	return fn, nil
}

// newStageFunction compiles the text of key, unless the library cache has it, and returns its entry
// point for the stage of key.
func (d *DeviceMetal) newStageFunction(src string, key failureKey) (mtlFunction, error) {
	if err := quarantine.check(key.text); err != nil {
		return mtlFunction{}, err
	}
	lib, err := d.libraryOf(src, key.text)
	if err != nil {
		return mtlFunction{}, err
	}
	fn := lib.newFunctionWithName(key.entry)
	if fn.id == 0 {
		return mtlFunction{}, fmt.Errorf("metal: the shader text has no function %q", key.entry)
	}
	// A function of another stage must not reach the link: the compiler service of the driver of an
	// Apple GPU stops for it, and a later link of the same text then crashes the process.
	if got := msgSend(fn.id, selFunctionType); got != key.stage {
		fn.release()
		return mtlFunction{}, fmt.Errorf("metal: the function %q is not an entry point of the stage (function type %d, want %d)", key.entry, got, key.stage)
	}
	return fn, nil
}

// textQuarantine holds the shader texts that no device of the process links again. A device adds both
// texts of a pipeline state whose link failed in the compiler service. On an Apple GPU, the driver
// keeps a broken entry for a function after such a failure, and the next link of the same text reads it
// and crashes the process. A new library of the same text does not help. The driver state belongs to
// the Metal device of the system, which every DeviceMetal of the process shares, so the quarantine
// belongs to the process too, and it lasts as long.
//
// The quarantine holds at most maxQuarantineEntries texts. A text that does not fit could reach the
// link again, so a full quarantine refuses every text.
type textQuarantine struct {
	mu    sync.Mutex
	texts map[textKey]struct{}
	full  bool
}

// quarantine is the quarantine of the process.
var quarantine = textQuarantine{texts: map[textKey]struct{}{}}

// check returns an error when the text of key must not reach a link.
func (q *textQuarantine) check(key textKey) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.checkLocked(key)
}

// checkLocked is check with q.mu held.
func (q *textQuarantine) checkLocked(key textKey) error {
	if q.full {
		return errors.New("metal: the compiler service failed for too many shader texts, so the process links no more shaders")
	}
	if _, bad := q.texts[key]; bad {
		return errors.New("metal: the compiler service failed for this shader text before, so the process does not link it again")
	}
	return nil
}

// add keeps the text of key out of every later link.
func (q *textQuarantine) add(key textKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.addLocked(key)
}

// addLocked is add with q.mu held.
func (q *textQuarantine) addLocked(key textKey) {
	if _, ok := q.texts[key]; ok {
		return
	}
	if len(q.texts) >= maxQuarantineEntries {
		q.full = true
		return
	}
	q.texts[key] = struct{}{}
}

// linkLocked serializes every pipeline link of the process with the quarantine table: under one
// lock it re-checks every key of keys, runs link, and quarantines every key on a compiler service
// failure before releasing the lock. Two devices that prepared functions for the same shader text
// concurrently therefore cannot both link it after one hits a compiler service failure.
func (d *DeviceMetal) linkQuarantined(keys []textKey, link func() *mtlError) error {
	quarantine.mu.Lock()
	for _, key := range keys {
		if err := quarantine.checkLocked(key); err != nil {
			quarantine.mu.Unlock()
			return err
		}
	}
	merr := link()
	var err error
	var unavailable bool
	if merr != nil {
		err = compileError(merr)
		unavailable = errors.Is(err, gpu3d.ErrCompilerUnavailable)
		if unavailable {
			for _, key := range keys {
				quarantine.addLocked(key)
			}
		}
	}
	quarantine.mu.Unlock()
	if unavailable {
		for _, key := range keys {
			d.libraries.remove(key)
		}
	}
	return err
}

// quarantineText keeps the text of key out of every later link of the process, see textQuarantine, and
// releases its library.
func (d *DeviceMetal) quarantineText(key textKey) {
	d.libraries.remove(key)
	quarantine.add(key)
}
