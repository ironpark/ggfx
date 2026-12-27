//go:build darwin && !ios && (amd64 || arm64)

package zigdriver

import (
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	caInitOnce         sync.Once
	caClassTransaction objc.Class
	caSelBegin         objc.SEL
	caSelSetDisable    objc.SEL
	caSelCommit        objc.SEL
	caSelFlush         objc.SEL
	caTransactionReady bool
)

func initCATransaction() {
	caInitOnce.Do(func() {
		_, _ = purego.Dlopen("/System/Library/Frameworks/QuartzCore.framework/QuartzCore", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		caClassTransaction = objc.GetClass("CATransaction")
		if caClassTransaction == 0 {
			return
		}
		caSelBegin = objc.RegisterName("begin")
		caSelSetDisable = objc.RegisterName("setDisableActions:")
		caSelCommit = objc.RegisterName("commit")
		caSelFlush = objc.RegisterName("flush")
		caTransactionReady = true
	})
}

func withCATransaction(fn func()) bool {
	initCATransaction()
	if !caTransactionReady {
		fn()
		return false
	}
	objc.ID(caClassTransaction).Send(caSelBegin)
	objc.ID(caClassTransaction).Send(caSelSetDisable, true)
	panicking := true
	defer func() {
		objc.ID(caClassTransaction).Send(caSelCommit)
		if !panicking {
			objc.ID(caClassTransaction).Send(caSelFlush)
		}
	}()
	fn()
	panicking = false
	return true
}
