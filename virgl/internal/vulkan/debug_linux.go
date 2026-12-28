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

//go:build linux && (amd64 || arm64)

package vulkan

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Names of the validation layer and of the extensions that the debug messenger needs.
const (
	validationLayerName         = "VK_LAYER_KHRONOS_validation"
	debugUtilsExtension         = "VK_EXT_debug_utils"
	validationFeaturesExtension = "VK_EXT_validation_features"
)

// maxValidationMessages is the number of messages that a validationLog keeps. It counts the ones
// after that and drops their text, so a loop that repeats one error does not fill the memory.
const maxValidationMessages = 64

// validationMessage is one message of the debug messenger.
type validationMessage struct {
	severity uint32 // one vkDebugUtilsMessageSeverity bit
	types    uint32 // vkDebugUtilsMessageType bits
	id       string // name of the message: a VUID of the specification, or a name of the layer
	number   int32  // number of the message
	text     string // the message
}

// String returns the message in one line.
func (m validationMessage) String() string {
	severity := "message"
	switch {
	case m.severity&vkDebugUtilsMessageSeverityErrorBitEXT != 0:
		severity = "error"
	case m.severity&vkDebugUtilsMessageSeverityWarningBitEXT != 0:
		severity = "warning"
	}
	return fmt.Sprintf("%s [%s]: %s", severity, m.id, m.text)
}

// validationLog collects the errors and the warnings that Vulkan reports for one instance. Vulkan
// calls the debug callback on the thread of the Vulkan call that has the problem, and several
// goroutines can make such calls, so each method is safe for concurrent use.
//
// A log takes a key in a table of the process until its release.
type validationLog struct {
	key uintptr // the user data of the messenger; 0 after release

	mu       sync.Mutex
	errors   []validationMessage // at most maxValidationMessages
	errorN   int                 // errors since the last take, also the ones without a text
	warnings []validationMessage // at most maxValidationMessages
	warningN int
}

// The debug callbacks of the process.
//
// purego keeps each callback forever and has room for about 2000 of them, so the package makes one
// callback and uses it for each messenger of each instance. The user data of a messenger is a key
// of debugLogs, not a pointer: a callback that arrives after the release of its log finds no log
// and does nothing.
var (
	debugCallbackOnce sync.Once
	debugCallbackAddr uintptr

	debugMu      sync.RWMutex
	debugLogs    = map[uintptr]*validationLog{}
	debugLastKey uintptr

	// debugPanics counts the panics that the callback recovered from. A panic must not cross into
	// the C code that called the callback.
	debugPanics atomic.Uint64
)

// debugCallback returns the address of the one debug callback of the process.
func debugCallback() uintptr {
	debugCallbackOnce.Do(func() {
		debugCallbackAddr = purego.NewCallback(debugTrampoline)
	})
	return debugCallbackAddr
}

// newValidationLog returns a log that the debug callback fills. The caller releases it after it
// destroyed each messenger and each instance that has the key of the log.
func newValidationLog() *validationLog {
	debugMu.Lock()
	defer debugMu.Unlock()
	debugLastKey++
	l := &validationLog{key: debugLastKey}
	debugLogs[l.key] = l
	return l
}

// release removes the log from the table of the process. The log keeps its messages. A callback
// that runs after release does nothing.
func (l *validationLog) release() {
	debugMu.Lock()
	defer debugMu.Unlock()
	delete(debugLogs, l.key)
}

// debugTrampoline is the PFN_vkDebugUtilsMessengerCallbackEXT of each messenger. It runs on the
// thread of a Vulkan call, inside that call, so it calls no Vulkan function and takes only the
// lock of its log. It returns VK_FALSE, as the specification requires of an application.
func debugTrampoline(severity, types uint32, data *vkDebugUtilsMessengerCallbackDataEXT, user uintptr) (abort uint32) {
	defer func() {
		if recover() != nil {
			debugPanics.Add(1)
		}
	}()
	debugMu.RLock()
	l := debugLogs[user]
	debugMu.RUnlock()
	if l == nil || data == nil {
		return uint32(vkFalse)
	}
	l.record(validationMessage{
		severity: severity,
		types:    types,
		id:       goString(data.pMessageIdName),
		number:   data.messageIdNumber,
		text:     goString(data.pMessage),
	})
	return uint32(vkFalse)
}

// record adds one message. It drops a message that is neither an error nor a warning.
func (l *validationLog) record(m validationMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case m.severity&vkDebugUtilsMessageSeverityErrorBitEXT != 0:
		l.errorN++
		if len(l.errors) < maxValidationMessages {
			l.errors = append(l.errors, m)
		}
	case m.severity&vkDebugUtilsMessageSeverityWarningBitEXT != 0:
		l.warningN++
		if len(l.warnings) < maxValidationMessages {
			l.warnings = append(l.warnings, m)
		}
	}
}

// takeErrors returns the errors since the last call and their number, and forgets them. The number
// is larger than the length of the slice when the log dropped the text of some errors.
func (l *validationLog) takeErrors() (errors []validationMessage, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	errors, n = l.errors, l.errorN
	l.errors, l.errorN = nil, 0
	return errors, n
}

// errorLines returns the errors since the last takeErrors, one line for each, and keeps them. A last
// line gives the number of the errors whose text the log dropped. It returns nil without an error.
func (l *validationLog) errorLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.errorN == 0 {
		return nil
	}
	lines := make([]string, 0, len(l.errors)+1)
	for _, e := range l.errors {
		lines = append(lines, oneLine(e.String()))
	}
	if l.errorN > len(l.errors) {
		lines = append(lines, fmt.Sprintf("%d more errors of the validation layer", l.errorN-len(l.errors)))
	}
	return lines
}

// takeWarnings returns the warnings since the last call and their number, and forgets them.
func (l *validationLog) takeWarnings() (warnings []validationMessage, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	warnings, n = l.warnings, l.warningN
	l.warnings, l.warningN = nil, 0
	return warnings, n
}

// messengerInfo returns the description of a messenger that sends each error and each warning of
// each type to the log. Its two last members are integers, not pointers of Go: the address of the
// C function of the callback, and the key of the log, which Vulkan passes back to the callback.
func (l *validationLog) messengerInfo() *vkDebugUtilsMessengerCreateInfoEXT {
	return &vkDebugUtilsMessengerCreateInfoEXT{
		sType:           vkStructureTypeDebugUtilsMessengerCreateInfoEXT,
		messageSeverity: vkDebugUtilsMessageSeverityErrorBitEXT | vkDebugUtilsMessageSeverityWarningBitEXT,
		messageType: vkDebugUtilsMessageTypeGeneralBitEXT | vkDebugUtilsMessageTypeValidationBitEXT |
			vkDebugUtilsMessageTypePerformanceBitEXT,
		pfnUserCallback: debugCallback(),
		pUserData:       l.key,
	}
}

// createDebugUtilsMessenger calls vkCreateDebugUtilsMessengerEXT for the log. The instance must
// have enabled VK_EXT_debug_utils.
func (in *instance) createDebugUtilsMessenger(l *validationLog) (vkDebugUtilsMessengerEXT, error) {
	if in.fn.createDebugUtilsMessengerEXT == 0 || in.fn.destroyDebugUtilsMessengerEXT == 0 {
		return 0, fmt.Errorf("vulkan: the instance has no %s", debugUtilsExtension)
	}
	info := l.messengerInfo()
	var messenger vkDebugUtilsMessengerEXT
	r, _, _ := purego.SyscallN(in.fn.createDebugUtilsMessengerEXT, uintptr(in.handle),
		uintptr(unsafe.Pointer(info)), 0, uintptr(unsafe.Pointer(&messenger)))
	runtime.KeepAlive(info)
	if err := vkResultError("vkCreateDebugUtilsMessengerEXT", resultOf(r)); err != nil {
		return 0, err
	}
	return messenger, nil
}

// destroyDebugUtilsMessenger calls vkDestroyDebugUtilsMessengerEXT. No other goroutine may call
// Vulkan with the instance or with an object of it during the call.
func (in *instance) destroyDebugUtilsMessenger(messenger vkDebugUtilsMessengerEXT) {
	if messenger == 0 {
		return
	}
	purego.SyscallN(in.fn.destroyDebugUtilsMessengerEXT, uintptr(in.handle), uintptr(messenger), 0)
}

// testReporter is the part of testing.TB that assertNoValidationErrors needs. The package does not
// import testing outside its tests.
type testReporter interface {
	Helper()
	Errorf(format string, args ...any)
	Logf(format string, args ...any)
}

// maxReportedErrors is the number of validation errors that assertNoValidationErrors prints.
const maxReportedErrors = 16

// assertNoValidationErrors fails the test for each error that the validation layer reported for
// the instance since the last call, and it logs the warnings. A test calls it after the work that
// it checks, and once more after it destroyed its objects, because the layer reports a leaked
// object at the destruction of the device and of the instance.
//
// It also fails the test when the instance was to validate and has no log, so a test cannot pass
// because the layer did not run. newInstance already refuses a missing layer.
func assertNoValidationErrors(t testReporter, in *instance) {
	t.Helper()
	if in == nil {
		t.Errorf("vulkan: no instance to check for validation errors")
		return
	}
	if in.log == nil {
		if in.validation {
			t.Errorf("vulkan: the instance asked for %s and has no validation log", validationLayerName)
		}
		return
	}
	if n := debugPanics.Swap(0); n != 0 {
		t.Errorf("vulkan: the debug callback recovered from %d panics", n)
	}
	if warnings, n := in.log.takeWarnings(); n != 0 {
		for _, w := range warnings {
			t.Logf("vulkan validation %s", oneLine(w.String()))
		}
		if n > len(warnings) {
			t.Logf("vulkan validation: %d more warnings", n-len(warnings))
		}
	}
	errors, n := in.log.takeErrors()
	for i, e := range errors {
		if i == maxReportedErrors {
			break
		}
		t.Errorf("vulkan validation %s", oneLine(e.String()))
	}
	if n > min(len(errors), maxReportedErrors) {
		t.Errorf("vulkan validation: %d more errors", n-min(len(errors), maxReportedErrors))
	}
}

// oneLine replaces the line breaks of a message of the layer, which has several lines.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
