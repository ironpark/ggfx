// Copyright 2026 The Ebitengine Authors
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
	"runtime"
	"structs"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DirectComposition composites the swap chain through a visual tree instead of binding it directly
// to the window. This lets the new content be shown in sync with the window bounds while the window
// is being resized, avoiding the momentary stretch that a plain HWND swap chain shows (#3477).

var (
	dcomp = windows.NewLazySystemDLL("dcomp.dll")

	procDCompositionCreateDevice = dcomp.NewProc("DCompositionCreateDevice")
)

var _IID_IDCompositionDevice = windows.GUID{Data1: 0xc37ea93a, Data2: 0xe7aa, Data3: 0x450d, Data4: [...]byte{0xb1, 0x6f, 0x97, 0x46, 0xcb, 0x04, 0x07, 0xf3}}

func _DCompositionCreateDevice(dxgiDevice unsafe.Pointer) (*_IDCompositionDevice, error) {
	if err := procDCompositionCreateDevice.Find(); err != nil {
		return nil, err
	}
	var device *_IDCompositionDevice
	r, _, _ := procDCompositionCreateDevice.Call(uintptr(dxgiDevice), uintptr(unsafe.Pointer(&_IID_IDCompositionDevice)), uintptr(unsafe.Pointer(&device)))
	if uint32(r) != uint32(windows.S_OK) {
		return nil, fmt.Errorf("directx: DCompositionCreateDevice failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return device, nil
}

type _DCOMPOSITION_FRAME_STATISTICS struct {
	_                      structs.HostLayout
	lastFrameTime          int64
	compositionRateNum     uint32
	compositionRateDen     uint32
	currentTime            int64
	timeFrequency          int64
	nextEstimatedFrameTime int64
}

type _IDCompositionDevice struct {
	_    structs.HostLayout
	vtbl *_IDCompositionDevice_Vtbl
}

type _IDCompositionDevice_Vtbl struct {
	_              structs.HostLayout
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr

	Commit                  uintptr
	WaitForCommitCompletion uintptr
	GetFrameStatistics      uintptr
	CreateTargetForHwnd     uintptr
	CreateVisual            uintptr
	// The rest of the methods are not used.
}

func (i *_IDCompositionDevice) Commit() error {
	r, _, _ := syscall.Syscall(i.vtbl.Commit, 1, uintptr(unsafe.Pointer(i)), 0, 0)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionDevice::Commit failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// WaitForCommitCompletion waits until the compositor has processed the last commit.
func (i *_IDCompositionDevice) WaitForCommitCompletion() error {
	r, _, _ := syscall.Syscall(i.vtbl.WaitForCommitCompletion, 1, uintptr(unsafe.Pointer(i)), 0, 0)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionDevice::WaitForCommitCompletion failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// GetFrameStatistics gets the times of the compositor's frames. Unlike the other methods, it does not
// block while another thread is in WaitForCommitCompletion.
func (i *_IDCompositionDevice) GetFrameStatistics(stats *_DCOMPOSITION_FRAME_STATISTICS) error {
	r, _, _ := syscall.Syscall(i.vtbl.GetFrameStatistics, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(stats)), 0)
	runtime.KeepAlive(stats)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionDevice::GetFrameStatistics failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

func (i *_IDCompositionDevice) CreateTargetForHwnd(hwnd windows.HWND, topmost bool) (*_IDCompositionTarget, error) {
	var t uintptr
	if topmost {
		t = 1
	}
	var target *_IDCompositionTarget
	r, _, _ := syscall.Syscall6(i.vtbl.CreateTargetForHwnd, 4, uintptr(unsafe.Pointer(i)), uintptr(hwnd), t, uintptr(unsafe.Pointer(&target)), 0, 0)
	if uint32(r) != uint32(windows.S_OK) {
		return nil, fmt.Errorf("directx: IDCompositionDevice::CreateTargetForHwnd failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return target, nil
}

func (i *_IDCompositionDevice) CreateVisual() (*_IDCompositionVisual, error) {
	var visual *_IDCompositionVisual
	r, _, _ := syscall.Syscall(i.vtbl.CreateVisual, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(&visual)), 0)
	if uint32(r) != uint32(windows.S_OK) {
		return nil, fmt.Errorf("directx: IDCompositionDevice::CreateVisual failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return visual, nil
}

func (i *_IDCompositionDevice) Release() uint32 {
	r, _, _ := syscall.Syscall(i.vtbl.Release, 1, uintptr(unsafe.Pointer(i)), 0, 0)
	return uint32(r)
}

type _IDCompositionTarget struct {
	_    structs.HostLayout
	vtbl *_IDCompositionTarget_Vtbl
}

type _IDCompositionTarget_Vtbl struct {
	_              structs.HostLayout
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr

	SetRoot uintptr
}

func (i *_IDCompositionTarget) SetRoot(visual *_IDCompositionVisual) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetRoot, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(visual)), 0)
	runtime.KeepAlive(visual)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionTarget::SetRoot failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

func (i *_IDCompositionTarget) Release() uint32 {
	r, _, _ := syscall.Syscall(i.vtbl.Release, 1, uintptr(unsafe.Pointer(i)), 0, 0)
	return uint32(r)
}

type _IDCompositionVisual struct {
	_    structs.HostLayout
	vtbl *_IDCompositionVisual_Vtbl
}

type _IDCompositionVisual_Vtbl struct {
	_              structs.HostLayout
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr

	SetOffsetX_Animation       uintptr
	SetOffsetX                 uintptr
	SetOffsetY_Animation       uintptr
	SetOffsetY                 uintptr
	SetTransform_Object        uintptr
	SetTransform               uintptr
	SetTransformParent         uintptr
	SetEffect                  uintptr
	SetBitmapInterpolationMode uintptr
	SetBorderMode              uintptr
	SetClip_Object             uintptr
	SetClip                    uintptr
	SetContent                 uintptr
	AddVisual                  uintptr
	RemoveVisual               uintptr
	// The rest of the methods are not used.
}

// _D2D_RECT_F is a rectangle in DirectComposition's float coordinates.
type _D2D_RECT_F struct {
	_      structs.HostLayout
	Left   float32
	Top    float32
	Right  float32
	Bottom float32
}

// _D2D_MATRIX_3X2_F is a 2D affine transform, row-major as in d2d1.h.
type _D2D_MATRIX_3X2_F struct {
	_   structs.HostLayout
	M11 float32
	M12 float32
	M21 float32
	M22 float32
	M31 float32
	M32 float32
}

// The slots of the methods in IDCompositionVisual's table, as dcomp.h declares it: the overloads of a
// method are in the reverse order of their declarations. A field added or removed above them fails
// to compile here.
var (
	_ [8]struct{}  = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetTransform) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [11]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetBitmapInterpolationMode) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [12]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetBorderMode) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [13]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetClip_Object) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [14]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetClip) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [15]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.SetContent) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [16]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.AddVisual) / unsafe.Sizeof(uintptr(0))]struct{}{}
	_ [17]struct{} = [unsafe.Offsetof(_IDCompositionVisual_Vtbl{}.RemoveVisual) / unsafe.Sizeof(uintptr(0))]struct{}{}
)

const (
	// _DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR scales a visual's bitmap without
	// blending its pixels.
	_DCOMPOSITION_BITMAP_INTERPOLATION_MODE_NEAREST_NEIGHBOR uint32 = 0

	// _DCOMPOSITION_BORDER_MODE_HARD draws the edges of a visual's bitmap without antialiasing.
	_DCOMPOSITION_BORDER_MODE_HARD uint32 = 1
)

// SetTransform sets the visual's transform, which also applies to its clip. It passes the matrix by
// pointer, as the method takes it.
func (i *_IDCompositionVisual) SetTransform(m *_D2D_MATRIX_3X2_F) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetTransform, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(m)), 0)
	runtime.KeepAlive(m)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetTransform failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// SetTranslation moves the visual by (x, y) through its transform, instead of calling SetOffsetX
// and SetOffsetY, whose float arguments syscall does not put in the floating-point registers on
// every architecture.
func (i *_IDCompositionVisual) SetTranslation(x, y float32) error {
	return i.SetTransform(&_D2D_MATRIX_3X2_F{M11: 1, M22: 1, M31: x, M32: y})
}

// SetBitmapInterpolationMode sets how the visual's bitmap is scaled, a
// DCOMPOSITION_BITMAP_INTERPOLATION_MODE.
func (i *_IDCompositionVisual) SetBitmapInterpolationMode(mode uint32) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetBitmapInterpolationMode, 2, uintptr(unsafe.Pointer(i)), uintptr(mode), 0)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetBitmapInterpolationMode failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// SetBorderMode sets how the edges of the visual's bitmap are drawn, a DCOMPOSITION_BORDER_MODE.
func (i *_IDCompositionVisual) SetBorderMode(mode uint32) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetBorderMode, 2, uintptr(unsafe.Pointer(i)), uintptr(mode), 0)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetBorderMode failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// ClearClip removes the visual's clip, as a new visual has none.
func (i *_IDCompositionVisual) ClearClip() error {
	r, _, _ := syscall.Syscall(i.vtbl.SetClip_Object, 2, uintptr(unsafe.Pointer(i)), 0, 0)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetClip failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// SetClipRect clips the visual and its children to rect, in the visual's own coordinates.
func (i *_IDCompositionVisual) SetClipRect(rect *_D2D_RECT_F) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetClip, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(rect)), 0)
	runtime.KeepAlive(rect)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetClip failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// AddVisual adds visual as a child. With insertAbove false, visual goes right below reference, or
// on top of all the children when reference is nil.
func (i *_IDCompositionVisual) AddVisual(visual *_IDCompositionVisual, insertAbove bool, reference *_IDCompositionVisual) error {
	var above uintptr
	if insertAbove {
		above = 1
	}
	r, _, _ := syscall.Syscall6(i.vtbl.AddVisual, 4, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(visual)), above, uintptr(unsafe.Pointer(reference)), 0, 0)
	runtime.KeepAlive(visual)
	runtime.KeepAlive(reference)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::AddVisual failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

// RemoveVisual removes the child visual.
func (i *_IDCompositionVisual) RemoveVisual(visual *_IDCompositionVisual) error {
	r, _, _ := syscall.Syscall(i.vtbl.RemoveVisual, 2, uintptr(unsafe.Pointer(i)), uintptr(unsafe.Pointer(visual)), 0)
	runtime.KeepAlive(visual)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::RemoveVisual failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

func (i *_IDCompositionVisual) SetContent(content unsafe.Pointer) error {
	r, _, _ := syscall.Syscall(i.vtbl.SetContent, 2, uintptr(unsafe.Pointer(i)), uintptr(content), 0)
	runtime.KeepAlive(content)
	if uint32(r) != uint32(windows.S_OK) {
		return fmt.Errorf("directx: IDCompositionVisual::SetContent failed: %w", handleError(windows.Handle(uint32(r))))
	}
	return nil
}

func (i *_IDCompositionVisual) Release() uint32 {
	r, _, _ := syscall.Syscall(i.vtbl.Release, 1, uintptr(unsafe.Pointer(i)), 0, 0)
	return uint32(r)
}
