//go:build darwin && !ios && (amd64 || arm64)

package zigdriver

import (
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	caInitOnce         sync.Once
	caObjcMsgSend      uintptr
	caArgsBegin        [2]uintptr
	caArgsSetDisable   [3]uintptr
	caArgsCommit       [2]uintptr
	caArgsFlush        [2]uintptr
	caTransactionReady bool
)

func initCATransaction() {
	caInitOnce.Do(func() {
		objcLib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		msgSend, err := purego.Dlsym(objcLib, "objc_msgSend")
		if err != nil || msgSend == 0 {
			return
		}
		_, _ = purego.Dlopen("/System/Library/Frameworks/QuartzCore.framework/QuartzCore", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		cls := objc.GetClass("CATransaction")
		if cls == 0 {
			return
		}
		caObjcMsgSend = msgSend
		caArgsBegin = [2]uintptr{uintptr(cls), uintptr(objc.RegisterName("begin"))}
		caArgsSetDisable = [3]uintptr{uintptr(cls), uintptr(objc.RegisterName("setDisableActions:")), 1}
		caArgsCommit = [2]uintptr{uintptr(cls), uintptr(objc.RegisterName("commit"))}
		caArgsFlush = [2]uintptr{uintptr(cls), uintptr(objc.RegisterName("flush"))}
		caTransactionReady = true
	})
}

func caTransactionBegin() bool {
	initCATransaction()
	if !caTransactionReady {
		return false
	}
	purego.SyscallN(caObjcMsgSend, caArgsBegin[:]...)
	purego.SyscallN(caObjcMsgSend, caArgsSetDisable[:]...)
	return true
}

func caTransactionEnd(flush bool) {
	purego.SyscallN(caObjcMsgSend, caArgsCommit[:]...)
	if flush {
		purego.SyscallN(caObjcMsgSend, caArgsFlush[:]...)
	}
}

func withCATransaction(fn func()) bool {
	if !caTransactionBegin() {
		fn()
		return false
	}
	panicking := true
	defer func() {
		caTransactionEnd(!panicking)
	}()
	fn()
	panicking = false
	return true
}
