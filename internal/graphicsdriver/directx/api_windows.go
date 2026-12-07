// Copyright 2022 The Ebiten Authors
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
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

const is64bit = unsafe.Sizeof(uintptr(0)) == 8

type handleError windows.Handle

func (h handleError) Error() string {
	return fmt.Sprintf("HANDLE(%d)", h)
}

func (h handleError) IsDeviceLost() bool {
	return h == _DXGI_ERROR_DEVICE_REMOVED || h == _DXGI_ERROR_DEVICE_HUNG || h == _DXGI_ERROR_DEVICE_RESET
}

type deviceLostError struct {
	err error
}

func (e deviceLostError) Error() string {
	return e.err.Error()
}

func (e deviceLostError) Unwrap() error {
	return e.err
}

func (e deviceLostError) IsDeviceLost() bool {
	return true
}

type (
	_BOOL int32
)

func boolToUintptr(v bool) uintptr {
	if v {
		return 1
	}
	return 0
}

const (
	_GWL_EXSTYLE = -20

	_WS_EX_NOREDIRECTIONBITMAP = 0x00200000
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")

	procGetWindowLongW = user32.NewProc("GetWindowLongW")
)

func _GetWindowLongW(hwnd windows.HWND, index int32) int32 {
	r, _, _ := procGetWindowLongW.Call(uintptr(hwnd), uintptr(index))
	return int32(r)
}
