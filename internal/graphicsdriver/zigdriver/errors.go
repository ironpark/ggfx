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

//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"bytes"
	"errors"
	"fmt"
)

type deviceLostSentinelError struct {
	msg string
}

func (e deviceLostSentinelError) Error() string      { return e.msg }
func (e deviceLostSentinelError) IsDeviceLost() bool { return true }

// Sentinel errors corresponding to native C ABI status codes and Go driver lifecycle states.
var (
	ErrInvalidArgument          = errors.New("zigdriver: invalid argument")
	ErrABIMismatch              = errors.New("zigdriver: ABI version mismatch")
	ErrBackendUnavailable       = errors.New("zigdriver: backend unavailable")
	ErrOutOfMemory              = errors.New("zigdriver: out of memory")
	ErrDeviceLost         error = deviceLostSentinelError{msg: "zigdriver: device lost"}
	ErrUnknownHandle            = errors.New("zigdriver: unknown handle")
	ErrDuplicateHandle          = errors.New("zigdriver: duplicate handle")
	ErrShaderCompile            = errors.New("zigdriver: shader compile failed")
	ErrUnsupported              = fmt.Errorf("zigdriver: %w", errors.ErrUnsupported)
	ErrMalformedBatch           = errors.New("zigdriver: malformed batch")
	ErrSurfaceLost              = errors.New("zigdriver: surface lost")
	ErrInternal                 = errors.New("zigdriver: internal error")
	ErrLeakDetected             = errors.New("zigdriver: memory leak detected")
	ErrClosed                   = errors.New("zigdriver: graphics device is closed")

	// ErrLibraryHashMismatch reports a driver library that does not match the hash pin set by
	// [LibrarySHA256] or GGFX_DRIVER_LIB_SHA256, or a malformed pin. The library was not opened.
	ErrLibraryHashMismatch = errors.New("zigdriver: driver library does not match its SHA-256 pin")
)

type statusError struct {
	op   string
	code int32
	msg  string
	// rolledBack is set by submitError: the failed call was ggfx_submit, which applies a batch
	// as a whole or not at all.
	rolledBack bool
}

func (e *statusError) Error() string {
	if e.msg != "" {
		return fmt.Sprintf("zigdriver: %s: %s (status=%d)", e.op, e.msg, e.code)
	}
	if s := statusSentinel(e.code); s != nil {
		return fmt.Sprintf("%s: %v (status=%d)", e.op, s, e.code)
	}
	return fmt.Sprintf("zigdriver: %s: status=%d", e.op, e.code)
}

func (e *statusError) Unwrap() error {
	return statusSentinel(e.code)
}

// IsDeviceLost reports whether this status error represents a terminal native
// GGFX_ERR_DEVICE_LOST failure so graphicscommand latches terminalErr immediately.
func (e *statusError) IsDeviceLost() bool {
	return e.code == StatusErrDeviceLost
}

// BatchRolledBack reports whether the native driver discarded the batch this error rejected:
// every command given to the driver since its last successful submission, with the images it
// created, the pixels it wrote and the draws it made. It is true for every failed
// ggfx_submit but a device loss, which IsDeviceLost reports instead, and false for the errors of
// other calls, such as a shader compile failure or a present failure after a committed batch.
// graphicscommand checks it on any command's error, as an early submission (a payload split or an
// arena rotation inside a command) can roll back the commands before that one.
func (e *statusError) BatchRolledBack() bool {
	return e.rolledBack && !e.IsDeviceLost()
}

func statusSentinel(code int32) error {
	switch code {
	case StatusErrInvalidArgument:
		return ErrInvalidArgument
	case StatusErrABIMismatch:
		return ErrABIMismatch
	case StatusErrBackendUnavailable:
		return ErrBackendUnavailable
	case StatusErrOutOfMemory:
		return ErrOutOfMemory
	case StatusErrDeviceLost:
		return ErrDeviceLost
	case StatusErrUnknownHandle:
		return ErrUnknownHandle
	case StatusErrDuplicateHandle:
		return ErrDuplicateHandle
	case StatusErrShaderCompile:
		return ErrShaderCompile
	case StatusErrUnsupported:
		return ErrUnsupported
	case StatusErrMalformedBatch:
		return ErrMalformedBatch
	case StatusErrSurfaceLost:
		return ErrSurfaceLost
	case StatusErrInternal:
		return ErrInternal
	case StatusErrLeakDetected:
		return ErrLeakDetected
	default:
		return nil
	}
}

func errBufToString(buf []byte) string {
	if len(buf) == 0 {
		return ""
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		return string(buf[:i])
	}
	return string(buf)
}

func statusToError(op string, code int32, errBuf []byte) error {
	if code == StatusOK {
		return nil
	}
	return &statusError{
		op:   op,
		code: code,
		msg:  errBufToString(errBuf),
	}
}

// submitError is the error of a ggfx_submit that returned code. The replayer validates a batch
// before it changes anything, and when executing it fails, discards the uncommitted command buffer
// and destroys the images it created; only disposals it already ran stay done, which the adapter
// re-queues idempotently. So the batch's draws, copies, writes and creations are all lost (see
// statusError.BatchRolledBack).
func submitError(code int32, errBuf []byte) error {
	if code == StatusOK {
		return nil
	}
	return &statusError{
		op:         "submit",
		code:       code,
		msg:        errBufToString(errBuf),
		rolledBack: true,
	}
}
