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

// Package metal draws with Apple Metal. It calls Metal and Foundation through purego, without cgo.
//
// # Ownership
//
// Every function of the package that returns an Objective-C object returns it with a reference that the
// caller owns, and the caller releases it once. That holds for the objects that Metal itself returns
// autoreleased, such as a command buffer and an encoder: the function retains them before it returns.
// A function that has to make an autoreleased object does it in an autorelease pool of its own, so no
// caller depends on a pool to own what it got.
//
// Metal also makes autoreleased objects of its own while it encodes. A caller that encodes a batch of
// work runs the batch in withAutoreleasePool, or these objects stay alive until the thread ends.
package metal

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

const (
	metalFramework      = "/System/Library/Frameworks/Metal.framework/Metal"
	foundationFramework = "/System/Library/Frameworks/Foundation.framework/Foundation"
	objcLibrary         = "/usr/lib/libobjc.A.dylib"
)

// nsUTF8StringEncoding is NSUTF8StringEncoding.
const nsUTF8StringEncoding = 4

// The symbols and classes that loadRuntime resolves. Nothing reads them before loadRuntime returned nil.
var (
	objcMsgSend                 uintptr // objc_msgSend
	fnAutoreleasePoolPush       uintptr // objc_autoreleasePoolPush
	fnAutoreleasePoolPop        uintptr // objc_autoreleasePoolPop
	fnCreateSystemDefaultDevice uintptr // MTLCreateSystemDefaultDevice
	fnCopyAllDevices            uintptr // MTLCopyAllDevices

	classNSString                    objc.Class
	classMTLCompileOptions           objc.Class
	classMTLTextureDescriptor        objc.Class
	classMTLRenderPipelineDescriptor objc.Class
	classMTLVertexDescriptor         objc.Class
	classMTLDepthStencilDescriptor   objc.Class
	classMTLStencilDescriptor        objc.Class
	classMTLSamplerDescriptor        objc.Class
	classMTLRenderPassDescriptor     objc.Class

	// The senders of floating-point arguments. A float or a double goes in a floating-point register
	// on arm64 and on amd64, which purego.SyscallN cannot load, so purego builds these calls of
	// objc_msgSend from their Go types.
	sendFloat64   func(id objc.ID, sel objc.SEL, a float64)
	sendFloat32   func(id objc.ID, sel objc.SEL, a float32)
	sendFloat32x4 func(id objc.ID, sel objc.SEL, a, b, c, d float32)
)

var (
	runtimeOnce sync.Once
	errRuntime  error
)

// loadRuntime loads Metal and Foundation and resolves what the package calls. It does the work once
// and returns the same result after that.
func loadRuntime() error {
	runtimeOnce.Do(func() {
		errRuntime = resolveRuntime()
	})
	return errRuntime
}

func resolveRuntime() error {
	libobjc, err := purego.Dlopen(objcLibrary, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("metal: %w", err)
	}
	// Foundation defines NSString and NSError. Metal links it, and the package loads it by name so that
	// it does not depend on that.
	if _, err := purego.Dlopen(foundationFramework, purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
		return fmt.Errorf("metal: %w", err)
	}
	metal, err := purego.Dlopen(metalFramework, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("metal: %w", err)
	}

	symbols := []struct {
		addr *uintptr
		lib  uintptr
		name string
	}{
		{&objcMsgSend, libobjc, "objc_msgSend"},
		{&fnAutoreleasePoolPush, libobjc, "objc_autoreleasePoolPush"},
		{&fnAutoreleasePoolPop, libobjc, "objc_autoreleasePoolPop"},
		{&fnCreateSystemDefaultDevice, metal, "MTLCreateSystemDefaultDevice"},
		{&fnCopyAllDevices, metal, "MTLCopyAllDevices"},
	}
	for _, s := range symbols {
		if *s.addr, err = purego.Dlsym(s.lib, s.name); err != nil {
			return fmt.Errorf("metal: %w", err)
		}
	}

	classes := []struct {
		class *objc.Class
		name  string
	}{
		{&classNSString, "NSString"},
		{&classMTLCompileOptions, "MTLCompileOptions"},
		{&classMTLTextureDescriptor, "MTLTextureDescriptor"},
		{&classMTLRenderPipelineDescriptor, "MTLRenderPipelineDescriptor"},
		{&classMTLVertexDescriptor, "MTLVertexDescriptor"},
		{&classMTLDepthStencilDescriptor, "MTLDepthStencilDescriptor"},
		{&classMTLStencilDescriptor, "MTLStencilDescriptor"},
		{&classMTLSamplerDescriptor, "MTLSamplerDescriptor"},
		{&classMTLRenderPassDescriptor, "MTLRenderPassDescriptor"},
	}
	for _, c := range classes {
		if *c.class = objc.GetClass(c.name); *c.class == 0 {
			return fmt.Errorf("metal: the class %s is missing", c.name)
		}
	}

	purego.RegisterFunc(&sendFloat64, objcMsgSend)
	purego.RegisterFunc(&sendFloat32, objcMsgSend)
	purego.RegisterFunc(&sendFloat32x4, objcMsgSend)
	registerStructSenders()
	return nil
}

// msgSendMaxArgs is the most words that msgSend passes: the receiver, the selector, and 18 arguments.
// The longest call of the package, a texture copy on amd64, takes 17.
const msgSendMaxArgs = 20

// msgSendArgs holds the words of a msgSend call. purego.SyscallN lets its arguments escape, so a
// buffer on the stack would move to the heap on every call.
var msgSendArgs = sync.Pool{New: func() any { return new([msgSendMaxArgs]uintptr) }}

// msgSend sends sel to id and returns the integer or pointer result. A message to a nil id returns 0.
//
// Each argument is one word: an integer, a pointer, or a part of a struct that the ABI passes in integer
// registers or on the stack. The words fill the integer registers that follow the receiver and the
// selector, and the rest go on the stack, eight bytes each, in order. That matches the C ABI of arm64
// and of amd64 for integers and pointers. The files structarg_darwin_arm64.go and
// structarg_darwin_amd64.go hold every call whose layout needs more thought than that. msgSend cannot
// pass a floating-point argument: see sendFloat64.
//
// A BOOL result is in the low byte of the word, and the other bytes are not defined.
//
// A pointer converted to uintptr in the arguments of the call stays valid until msgSend returns.
//
//go:uintptrescapes
func msgSend(id objc.ID, sel objc.SEL, args ...uintptr) uintptr {
	if len(args) > msgSendMaxArgs-2 {
		panic("metal: too many arguments of a message")
	}
	buf := msgSendArgs.Get().(*[msgSendMaxArgs]uintptr)
	buf[0], buf[1] = uintptr(id), uintptr(sel)
	n := 2 + copy(buf[2:], args)
	r, _, _ := purego.SyscallN(objcMsgSend, buf[:n]...)
	msgSendArgs.Put(buf)
	return r
}

// msgSendBool sends sel to id and returns its BOOL result.
//
//go:uintptrescapes
func msgSendBool(id objc.ID, sel objc.SEL, args ...uintptr) bool {
	return uint8(msgSend(id, sel, args...)) != 0
}

// ptrOf returns the address p, which is not Go memory, as a pointer. The conversion goes through memory
// because the address did not come from a Go pointer, which is the only source of a uintptr that
// unsafe.Pointer(p) accepts.
func ptrOf(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// boolArg returns b as a BOOL argument.
func boolArg(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

// objcAutoreleasePoolPush opens an autorelease pool on the calling thread and returns its token.
// The caller stays on the thread until it passed the token to objcAutoreleasePoolPop.
func objcAutoreleasePoolPush() uintptr {
	pool, _, _ := purego.SyscallN(fnAutoreleasePoolPush)
	return pool
}

// objcAutoreleasePoolPop closes the pool of the token and releases the objects in it. It runs on the
// thread that opened the pool, and pools close in the reverse order of their opening.
func objcAutoreleasePoolPop(pool uintptr) {
	purego.SyscallN(fnAutoreleasePoolPop, pool)
}

// withAutoreleasePool runs fn with an autorelease pool. An object that fn got autoreleased is gone when
// withAutoreleasePool returns, unless fn retained it.
//
// A pool belongs to a thread, so the goroutine is locked to its thread while fn runs. Calls nest.
// The pool closes also when fn panics.
func withAutoreleasePool(fn func()) {
	runtime.LockOSThread()
	pool := objcAutoreleasePoolPush()
	defer func() {
		objcAutoreleasePoolPop(pool)
		runtime.UnlockOSThread()
	}()
	fn()
}

// retain adds a reference to id and returns id. A nil id stays nil.
func retain(id objc.ID) objc.ID {
	if id != 0 {
		msgSend(id, selRetain)
	}
	return id
}

// release drops one reference to id. A nil id is ignored.
func release(id objc.ID) {
	if id != 0 {
		msgSend(id, selRelease)
	}
}

// respondsToSelector reports whether the object id has a method for sel. It tells whether the running
// macOS has a method that a later release added.
func respondsToSelector(id objc.ID, sel objc.SEL) bool {
	return id != 0 && msgSendBool(id, selRespondsToSelector, uintptr(sel))
}

// nsString returns a new NSString with the text s. The caller releases it. The result is nil when s is
// not valid UTF-8: an NSString cannot hold such text, and Metal raises an exception for a nil string.
func nsString(s string) objc.ID {
	if !utf8.ValidString(s) {
		return 0
	}
	str := objc.ID(msgSend(objc.ID(classNSString), selAlloc))
	return objc.ID(msgSend(str, selInitWithBytesLengthEncoding,
		uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(len(s)), nsUTF8StringEncoding))
}

// goString returns the text of the NSString str as UTF-8. A character that UTF-8 cannot hold, an
// unpaired surrogate, becomes a replacement. A nil str is the empty string.
func goString(str objc.ID) string {
	if str == 0 {
		return ""
	}
	var s string
	withAutoreleasePool(func() {
		data := objc.ID(msgSend(str, selDataUsingEncodingAllowLossyConversion, nsUTF8StringEncoding, 1))
		n := msgSend(data, selLength)
		p := msgSend(data, selBytes)
		if p == 0 || n == 0 {
			return
		}
		s = string(unsafe.Slice((*byte)(ptrOf(p)), n))
	})
	return s
}

// mtlError is an NSError: its domain, its code in the domain, and its localized description.
//
// The functions of the package return a *mtlError, not an error, so a caller compares the pointer with
// nil before it converts it to an error.
type mtlError struct {
	domain  string // such as mtlLibraryErrorDomain or mtlCommandBufferErrorDomain
	code    int    // meaning depends on the domain
	message string // localized description, UTF-8, of any length
}

// Error returns the description with the domain and the code.
func (e *mtlError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("metal: %s (%s %d)", e.message, e.domain, e.code)
}

// errorDomainPackage is the domain of an mtlError that the package made, not Metal.
const errorDomainPackage = "ggfx.virgl.metal"

// packageError returns an mtlError of the package itself.
func packageError(message string) *mtlError {
	return &mtlError{domain: errorDomainPackage, message: message}
}

// nsErrorInfo returns the domain, the code, and the description of the NSError nsErr, or nil for a nil
// nsErr. It copies the text, so the result outlives nsErr.
func nsErrorInfo(nsErr objc.ID) *mtlError {
	if nsErr == 0 {
		return nil
	}
	e := &mtlError{}
	withAutoreleasePool(func() {
		e.domain = goString(objc.ID(msgSend(nsErr, selDomain)))
		e.code = int(msgSend(nsErr, selCode))
		e.message = goString(objc.ID(msgSend(nsErr, selLocalizedDescription)))
	})
	return e
}

var errNoDevice = errors.New("metal: the system has no Metal device")
