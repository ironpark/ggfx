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
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// TestDevice3DPendingMemory closes or updates many textures or buffers, without a draw or a read. Direct3D 11
// keeps the memory of a closed resource and of an update until the GPU ran the commands before it and a flush
// followed. Without both, the memory of the process passes the limit in each case on some device. WARP keeps
// no memory for an update and little for a thin texture, so these cases protect the code only on a GPU.
func TestDevice3DPendingMemory(t *testing.T) {
	const (
		size  = 16 << 20
		limit = 384 // MiB
	)
	big := gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	thin := gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageRenderTarget}
	depth := gpu3d.TextureDesc{Width: 2048, Height: 2048, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil}
	vertices := gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex}
	update := func(desc gpu3d.TextureDesc) func(*testing.T, *Device3D) func() {
		return func(t *testing.T, d *Device3D) func() {
			row := desc.Width * desc.Format.Size()
			tex, data := mustTexture(t, d, desc), make([]byte, row*desc.Height)
			return func() {
				if err := tex.Update(tex.bounds(), data, row); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	closeTexture := func(desc gpu3d.TextureDesc) func(*testing.T, *Device3D) func() {
		return func(t *testing.T, d *Device3D) func() {
			return func() { mustTexture(t, d, desc).Close() }
		}
	}
	for _, c := range []struct {
		name  string
		count int
		limit int                                    // MiB
		start func(t *testing.T, d *Device3D) func() // returns the step that runs count times
	}{
		{"closed textures", 64, limit, closeTexture(big)},
		{"closed thin textures", 2048, limit, closeTexture(thin)}, // each takes 512 KiB on some GPUs
		{"closed depth textures", 64, limit, closeTexture(depth)},
		{"closed buffers", 64, limit, func(t *testing.T, d *Device3D) func() {
			return func() { mustBuffer(t, d, vertices).Close() }
		}},
		{"closed small buffers", 50000, 50, func(t *testing.T, d *Device3D) func() {
			return func() {
				b, err := d.NewBuffer(gpu3d.BufferDesc{Size: 16, Usage: gpu3d.UsageVertex})
				if err != nil {
					t.Fatal(err)
				}
				b.Close()
			}
		}},
		{"texture updates", 64, limit, update(big)},
		{"thin texture updates", 8192, limit, update(gpu3d.TextureDesc{Width: 1, Height: 8192, Format: gpu3d.FormatR8, Usage: gpu3d.UsageSampled})},
		{"buffer updates", 64, limit, func(t *testing.T, d *Device3D) func() {
			buf, data := mustBuffer(t, d, vertices), make([]byte, size)
			return func() {
				if err := buf.Update(0, data); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			forEachResourceDevice(t, func(t *testing.T, d *Device3D, _ Device3DOptions) {
				step := c.start(t, d)
				d.context.Flush()
				start, growth := privateBytes(t), 0
				for range c.count {
					step()
					growth = max(growth, privateBytes(t)-start)
				}
				t.Logf("the memory grew by %d MiB", growth>>20)
				if growth>>20 > c.limit {
					t.Fatalf("the memory grew by %d MiB, want at most %d MiB", growth>>20, c.limit)
				}
			})
		})
	}
}

// memoryCounters is PROCESS_MEMORY_COUNTERS_EX of psapi.h.
type memoryCounters struct {
	size, faults                         uint32
	peakWorkingSet, workingSet           uintptr
	peakPagedPool, pagedPool             uintptr
	peakNonPagedPool, nonPagedPool       uintptr
	pagefile, peakPagefile, privateUsage uintptr
}

// privateBytes returns the bytes that the process has committed for itself.
func privateBytes(t *testing.T) int {
	t.Helper()
	m := memoryCounters{size: uint32(unsafe.Sizeof(memoryCounters{}))}
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")
	ok, _, err := proc.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&m)), uintptr(m.size))
	if ok == 0 {
		t.Fatalf("K32GetProcessMemoryInfo: %v", err)
	}
	return int(m.privateUsage)
}
