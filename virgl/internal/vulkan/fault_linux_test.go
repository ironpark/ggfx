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
	"errors"
	"fmt"
	"image"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// The tests of this file make one Vulkan function of a device fail. A device calls Vulkan through the
// addresses of deviceFuncs, so a test puts the address of a C function of its own there. purego makes
// such a function of a Go function, and it keeps each one until the process ends, so the hooks come from
// a pool that the tests share.

// garbageHandle is the value that a create function of a test stores for the object that it does not
// create. Vulkan gives the output of a failed function no value, and a driver can leave anything there.
const garbageHandle = 0xdeadbeefcafef00d

// resultWord returns a VkResult as the return value of a C function.
func resultWord(r vkResult) uintptr {
	return uintptr(uint32(r))
}

// createHook stands in for a Vulkan function that creates one object and has the arguments (device,
// pCreateInfo, pAllocator, pHandle), which each one of them has but vkCreateGraphicsPipelines.
type createHook struct {
	addr uintptr // the C function
	// real is the function of the driver, which takes each call that does not fail. With 0 each call
	// fails.
	real uintptr
	// failAt is the number of the call that fails, from 1. With 0 each call fails. A call that fails
	// stores garbageHandle and returns VK_ERROR_OUT_OF_HOST_MEMORY.
	failAt int
	calls  int
}

func (h *createHook) call(dev, info, alloc uintptr, out *uint64) uintptr {
	h.calls++
	if h.real == 0 || h.failAt == 0 || h.calls == h.failAt {
		*out = garbageHandle
		return resultWord(vkErrorOutOfHostMemory)
	}
	r, _, _ := purego.SyscallN(h.real, dev, info, alloc, uintptr(unsafe.Pointer(out)))
	return r
}

// destroyHook stands in for a Vulkan function that destroys one object and has the arguments (device,
// handle, pAllocator). It keeps each handle and passes it on to the function of the driver, but
// garbageHandle, which would crash the driver before the test can report it.
type destroyHook struct {
	addr    uintptr
	real    uintptr
	handles []uint64
}

func (h *destroyHook) call(dev uintptr, handle uint64, alloc uintptr) {
	h.handles = append(h.handles, handle)
	if h.real != 0 && handle != garbageHandle {
		purego.SyscallN(h.real, dev, uintptr(handle), alloc)
	}
}

// resultHook stands in for a Vulkan function with up to five arguments that are integers or pointers,
// and that returns a VkResult. It first calls the function of the driver, when real is not 0, and then
// returns result when that is not VK_SUCCESS. So a wait that the hook makes fail did wait, and the test
// can free the objects of the command buffer after it.
type resultHook struct {
	addr   uintptr
	real   uintptr
	result vkResult
	calls  int
}

func (h *resultHook) call(a0, a1, a2, a3, a4 uintptr) uintptr {
	h.calls++
	var r uintptr
	if h.real != 0 {
		r, _, _ = purego.SyscallN(h.real, a0, a1, a2, a3, a4)
	}
	if h.result != vkSuccess {
		return resultWord(h.result)
	}
	return r
}

// hookPool holds the hooks that no test uses.
var hookPool struct {
	mu      sync.Mutex
	create  []*createHook
	destroy []*destroyHook
	result  []*resultHook
}

// newCreateHook returns a create hook in which each call fails, until the test sets real and failAt.
func newCreateHook(t *testing.T) *createHook {
	t.Helper()
	hookPool.mu.Lock()
	defer hookPool.mu.Unlock()
	var h *createHook
	if n := len(hookPool.create); n > 0 {
		h, hookPool.create = hookPool.create[n-1], hookPool.create[:n-1]
	} else {
		h = &createHook{}
		h.addr = purego.NewCallback(h.call)
	}
	*h = createHook{addr: h.addr}
	t.Cleanup(func() {
		hookPool.mu.Lock()
		defer hookPool.mu.Unlock()
		hookPool.create = append(hookPool.create, h)
	})
	return h
}

// newDestroyHook returns a destroy hook that passes each handle on to real.
func newDestroyHook(t *testing.T, real uintptr) *destroyHook {
	t.Helper()
	hookPool.mu.Lock()
	defer hookPool.mu.Unlock()
	var h *destroyHook
	if n := len(hookPool.destroy); n > 0 {
		h, hookPool.destroy = hookPool.destroy[n-1], hookPool.destroy[:n-1]
	} else {
		h = &destroyHook{}
		h.addr = purego.NewCallback(h.call)
	}
	*h = destroyHook{addr: h.addr, real: real}
	t.Cleanup(func() {
		hookPool.mu.Lock()
		defer hookPool.mu.Unlock()
		hookPool.destroy = append(hookPool.destroy, h)
	})
	return h
}

// newResultHook returns a result hook that calls real, when it is not 0, and then returns result.
func newResultHook(t *testing.T, real uintptr, result vkResult) *resultHook {
	t.Helper()
	hookPool.mu.Lock()
	defer hookPool.mu.Unlock()
	var h *resultHook
	if n := len(hookPool.result); n > 0 {
		h, hookPool.result = hookPool.result[n-1], hookPool.result[:n-1]
	} else {
		h = &resultHook{}
		h.addr = purego.NewCallback(h.call)
	}
	*h = resultHook{addr: h.addr, real: real, result: result}
	t.Cleanup(func() {
		hookPool.mu.Lock()
		defer hookPool.mu.Unlock()
		hookPool.result = append(hookPool.result, h)
	})
	return h
}

// swapProc puts the address addr into the function p of a device. The function that it returns puts the
// old address back, and the end of the test calls it too: the device then closes with the functions of
// the driver.
func swapProc(t *testing.T, p *uintptr, addr uintptr) (restore func()) {
	t.Helper()
	old, done := *p, false
	*p = addr
	restore = func() {
		if !done {
			*p, done = old, true
		}
	}
	t.Cleanup(restore)
	return restore
}

// pipelineCreateHook is the C function of failPipelines.
var pipelineCreateHook struct {
	once sync.Once
	addr uintptr
}

// failPipelines returns a vkCreateGraphicsPipelines that stores garbageHandle and fails.
func failPipelines() uintptr {
	pipelineCreateHook.once.Do(func() {
		pipelineCreateHook.addr = purego.NewCallback(func(dev, cache, count, infos, alloc uintptr, out *uint64) uintptr {
			*out = garbageHandle
			return resultWord(vkErrorOutOfHostMemory)
		})
	})
	return pipelineCreateHook.addr
}

// TestCreatedHandle checks the rule of each function that creates one object: a failure gives the handle
// 0, whatever the function stored, and only VK_SUCCESS gives the handle.
func TestCreatedHandle(t *testing.T) {
	if h, err := created(vkBuffer(7), "vkCreateBuffer", resultWord(vkSuccess)); h != 7 || err != nil {
		t.Errorf("created after VK_SUCCESS = %#x, %v, want 7 and no error", h, err)
	}
	// The high half of the register of a C function that returns an int32 is not defined.
	if h, err := created(vkFence(7), "vkCreateFence", resultWord(vkSuccess)|0xabcd<<32); h != 7 || err != nil {
		t.Errorf("created after VK_SUCCESS with a high half = %#x, %v, want 7 and no error", h, err)
	}
	for _, res := range []vkResult{vkErrorOutOfHostMemory, vkErrorOutOfDeviceMemory, vkErrorDeviceLost, vkErrorUnknown, vkIncomplete, vkPipelineCompileRequired} {
		h, err := created(vkPipeline(garbageHandle), "vkCreateGraphicsPipelines", resultWord(res))
		if h != 0 || err == nil || !strings.Contains(err.Error(), "vkCreateGraphicsPipelines") {
			t.Errorf("created after %v = %#x, %v, want 0 and an error", res, h, err)
		}
	}
}

// TestCreateFailureReturnsNoHandle calls each method of a device that creates one object with a function
// that stores garbageHandle and fails. No method may return what the function stored: the caller would
// keep it, and its cleanup would destroy an object that does not exist. The test needs no Vulkan.
func TestCreateFailureReturnsNoHandle(t *testing.T) {
	h := newCreateHook(t)
	d := &device{handle: 1, info: &physicalDeviceInfo{}}
	fn := &d.fn
	for _, p := range []*uintptr{
		&fn.createBuffer, &fn.createImage, &fn.createImageView, &fn.allocateMemory, &fn.createSampler,
		&fn.createShaderModule, &fn.createDescriptorSetLayout, &fn.createPipelineLayout, &fn.createDescriptorPool,
		&fn.createPipelineCache, &fn.createCommandPool, &fn.createFence,
	} {
		*p = h.addr
	}
	fn.createGraphicsPipelines = failPipelines()
	calls := []struct {
		name string
		call func() (uint64, error)
	}{
		{"createBuffer", func() (uint64, error) { v, err := d.createBuffer(&vkBufferCreateInfo{}); return uint64(v), err }},
		{"createImage", func() (uint64, error) { v, err := d.createImage(&vkImageCreateInfo{}); return uint64(v), err }},
		{"createImageView", func() (uint64, error) { v, err := d.createImageView(&vkImageViewCreateInfo{}); return uint64(v), err }},
		{"allocateMemory", func() (uint64, error) { v, err := d.allocateMemory(&vkMemoryAllocateInfo{}); return uint64(v), err }},
		{"createSampler", func() (uint64, error) { v, err := d.createSampler(&vkSamplerCreateInfo{}); return uint64(v), err }},
		{"createShaderModule", func() (uint64, error) { v, err := d.createShaderModule([]uint32{spirvMagic}); return uint64(v), err }},
		{"createDescriptorSetLayout", func() (uint64, error) {
			v, err := d.createDescriptorSetLayout(&vkDescriptorSetLayoutCreateInfo{})
			return uint64(v), err
		}},
		{"createPipelineLayout", func() (uint64, error) {
			v, err := d.createPipelineLayout(&vkPipelineLayoutCreateInfo{})
			return uint64(v), err
		}},
		{"createDescriptorPool", func() (uint64, error) {
			v, err := d.createDescriptorPool(&vkDescriptorPoolCreateInfo{})
			return uint64(v), err
		}},
		{"createPipelineCache", func() (uint64, error) { v, err := d.createPipelineCache(); return uint64(v), err }},
		{"createCommandPool", func() (uint64, error) { v, err := d.createCommandPool(0); return uint64(v), err }},
		{"createFence", func() (uint64, error) { v, err := d.createFence(false); return uint64(v), err }},
		{"createGraphicsPipeline", func() (uint64, error) {
			v, err := d.createGraphicsPipeline(0, &vkGraphicsPipelineCreateInfo{})
			return uint64(v), err
		}},
	}
	for _, c := range calls {
		handle, err := c.call()
		if handle != 0 || !errors.Is(err, errOutOfHostMemory) {
			t.Errorf("%s with a function that fails = %#x, %v, want 0 and the error of the function", c.name, handle, err)
		}
	}
	if want := len(calls) - 1; h.calls != want {
		t.Errorf("the create function ran %d times, want %d", h.calls, want)
	}
}

// TestPartialTextureDestroysItsObjectsOnce creates a depth texture, which has two views, with a
// vkCreateImageView that stores garbageHandle and fails at the first or at the second view. The device
// then destroys each object that it created before exactly once, and it never destroys what the failed
// function stored.
func TestPartialTextureDestroysItsObjectsOnce(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	desc := gpu3d.TextureDesc{Width: deviceSide, Height: deviceSide, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled}
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("view %d fails", failAt), func(t *testing.T) {
			create := newCreateHook(t)
			create.real, create.failAt = d.dev.fn.createImageView, failAt
			views := newDestroyHook(t, d.dev.fn.destroyImageView)
			images := newDestroyHook(t, d.dev.fn.destroyImage)
			restores := []func(){
				swapProc(t, &d.dev.fn.createImageView, create.addr),
				swapProc(t, &d.dev.fn.destroyImageView, views.addr),
				swapProc(t, &d.dev.fn.destroyImage, images.addr),
			}
			textures, blocks := len(d.textures), d.mem.count
			tex, err := d.NewTexture(desc)
			for _, restore := range restores {
				restore()
			}
			if tex != nil || !errors.Is(err, errOutOfHostMemory) {
				t.Fatalf("NewTexture = %v, %v, want the error of vkCreateImageView", tex, err)
			}
			if create.calls != failAt {
				t.Errorf("vkCreateImageView ran %d times, want %d", create.calls, failAt)
			}
			if slices.Contains(views.handles, garbageHandle) || slices.Contains(images.handles, garbageHandle) {
				t.Errorf("the device destroyed the handle of the failed function: views %#x, images %#x", views.handles, images.handles)
			}
			if len(views.handles) != failAt-1 || slices.Contains(views.handles, 0) {
				t.Errorf("the device destroyed the views %#x, want the %d views that it created", views.handles, failAt-1)
			}
			if len(images.handles) != 1 || images.handles[0] == 0 {
				t.Errorf("the device destroyed the images %#x, want the one image once", images.handles)
			}
			if len(d.textures) != textures || d.mem.count > max(blocks, 1) {
				t.Errorf("the device keeps %d textures and %d memory blocks, had %d and %d", len(d.textures), d.mem.count, textures, blocks)
			}
			if err := d.Lost(); err != nil {
				t.Errorf("Lost after the failure: %v", err)
			}
		})
	}
	// The device still creates the texture.
	depth := f.texture(deviceSide, deviceSide, gpu3d.FormatD24S8, gpu3d.UsageDepthStencil|gpu3d.UsageSampled)
	if depth.view == 0 || depth.sampleView == 0 || depth.view == depth.sampleView {
		t.Errorf("the views of a depth texture are %#x and %#x", depth.view, depth.sampleView)
	}
	f.requireIdle("at the end")
}

// TestPartialSubmitSlotAndLayouts checks the other objects that the device creates in steps: a submit
// slot whose fence or whose command pool fails, and the layouts of the device. Each field of a failed
// step stays 0, so the cleanup destroys only the objects of the steps before.
func TestPartialSubmitSlotAndLayouts(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d

	t.Run("fence", func(t *testing.T) {
		create := newCreateHook(t)
		restore := swapProc(t, &d.dev.fn.createFence, create.addr)
		fences := newDestroyHook(t, d.dev.fn.destroyFence)
		pools := newDestroyHook(t, d.dev.fn.destroyCommandPool)
		swapProc(t, &d.dev.fn.destroyFence, fences.addr)
		swapProc(t, &d.dev.fn.destroyCommandPool, pools.addr)
		var s submitSlot
		err := d.newSubmitSlot(&s)
		restore()
		if !errors.Is(err, errOutOfHostMemory) || s.fence != 0 || s.pool == 0 || s.cb == 0 {
			t.Fatalf("newSubmitSlot = %v with the pool %#x, the command buffer %#x, and the fence %#x; want a pool, a command buffer, and no fence", err, s.pool, s.cb, s.fence)
		}
		pool := uint64(s.pool)
		d.destroySubmitSlot(&s)
		if len(fences.handles) != 0 || len(pools.handles) != 1 || pools.handles[0] != pool {
			t.Errorf("the cleanup destroyed the fences %#x and the command pools %#x, want only the pool %#x", fences.handles, pools.handles, pool)
		}
	})

	t.Run("command pool", func(t *testing.T) {
		create := newCreateHook(t)
		restore := swapProc(t, &d.dev.fn.createCommandPool, create.addr)
		fences := newDestroyHook(t, d.dev.fn.destroyFence)
		pools := newDestroyHook(t, d.dev.fn.destroyCommandPool)
		swapProc(t, &d.dev.fn.destroyFence, fences.addr)
		swapProc(t, &d.dev.fn.destroyCommandPool, pools.addr)
		var s submitSlot
		err := d.newSubmitSlot(&s)
		restore()
		if !errors.Is(err, errOutOfHostMemory) || s.fence != 0 || s.pool != 0 || s.cb != 0 {
			t.Fatalf("newSubmitSlot = %v with the pool %#x, the command buffer %#x, and the fence %#x; want none", err, s.pool, s.cb, s.fence)
		}
		d.destroySubmitSlot(&s)
		if len(fences.handles) != 0 || len(pools.handles) != 0 {
			t.Errorf("the cleanup destroyed the fences %#x and the command pools %#x, want none", fences.handles, pools.handles)
		}
	})

	t.Run("layouts", func(t *testing.T) {
		// A second device of the same VkDevice takes the layouts, so the ones of d stay.
		for _, c := range []struct {
			name    string
			proc    *uintptr
			failAt  int
			layouts int // descriptor set layouts that the device created before the failure
		}{
			{"the second descriptor set layout", &d.dev.fn.createDescriptorSetLayout, 2, 1},
			{"the pipeline layout", &d.dev.fn.createPipelineLayout, 1, 2},
		} {
			create := newCreateHook(t)
			create.real, create.failAt = *c.proc, c.failAt
			restore := swapProc(t, c.proc, create.addr)
			other := &DeviceVulkan{dev: d.dev}
			err := other.createSetLayouts()
			restore()
			made := 0
			for _, l := range other.setLayouts {
				if l == vkDescriptorSetLayout(garbageHandle) {
					t.Errorf("%s: a descriptor set layout is the handle of the failed function", c.name)
					continue
				}
				if l != 0 {
					made++
					d.dev.destroyDescriptorSetLayout(l)
				}
			}
			if !errors.Is(err, errOutOfHostMemory) || other.layout != 0 || made != c.layouts {
				t.Errorf("%s: createSetLayouts = %v with the pipeline layout %#x and %d descriptor set layouts, want 0 and %d", c.name, err, other.layout, made, c.layouts)
			}
		}
	})
	f.requireIdle("at the end")
}

// flight is a device with one command buffer in flight, and what the tests of a failed fence watch.
type flight struct {
	f      *deviceFixture
	d      *DeviceVulkan
	slot   *submitSlot    // the slot of the command buffer in flight
	target *textureVulkan // a target of the command buffer, which stays open
	call   gpu3d.DrawCall // a draw into target
	// freed counts the calls of a retired object of the command buffer, which the device calls when the
	// fence of the command buffer is signaled.
	freed int
	// images holds the images that the device destroyed. A target of the command buffer is closed, so
	// the device destroys its image when the command buffer completed.
	images *destroyHook

	// What the device held when the command buffer was in flight.
	done                                 uint64
	retired, sets, poolSets, ringOff, in int
}

// newFlight draws into two targets with constants, submits the command buffer, and closes one of the
// targets, so the command buffer in flight holds descriptor sets, constants of the ring, and retired
// objects.
//
// The device does not learn the state of the fence: the command buffer stays in flight for it. The test
// itself waits for the fence with the function of Vulkan, so the GPU is done in fact, and a device that
// frees an object of the command buffer too early fails the test and does not crash the driver.
func newFlight(t *testing.T) *flight {
	t.Helper()
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceTintFS))
	vb := f.quad([3]float32{0, 1, 0})
	x := &flight{f: f, d: d, target: f.target()}
	gone := f.target()
	for _, target := range []*textureVulkan{gone, x.target} {
		x.call = f.call(target, p, vb)
		x.call.FSConstants = floatBytes(1, 1, 1, 1)
		f.must(d.Draw(x.call))
	}
	d.flush()
	if d.cb != 0 || len(d.inflight) != 1 {
		t.Fatalf("after the submit: command buffer %#x and %d in flight, want 0 and 1", d.cb, len(d.inflight))
	}
	x.slot = d.inflight[0]
	if signaled, err := d.dev.waitForFences([]vkFence{x.slot.fence}, math.MaxUint64); err != nil || !signaled {
		t.Fatalf("the wait for the command buffer: signaled %t, %v", signaled, err)
	}
	if d.done >= x.slot.serial {
		t.Fatalf("the device took the command buffer %d as complete", x.slot.serial)
	}
	x.images = newDestroyHook(t, d.dev.fn.destroyImage)
	swapProc(t, &d.dev.fn.destroyImage, x.images.addr)
	gone.Close()
	d.retire(x.slot.serial, 0, func() { x.freed++ })
	x.done, x.retired, x.sets, x.in = d.done, len(d.retired), len(x.slot.sets), d.inflightBytes
	x.poolSets, x.ringOff = x.slot.pools[0].sets, d.ring.cur.off
	if x.retired != 2 || x.sets == 0 || x.poolSets == 0 || x.ringOff == 0 || x.in == 0 || len(x.images.handles) != 0 {
		t.Fatalf("the command buffer in flight holds %d retired objects, %d sets, %d sets of its pool, %d bytes of the ring, and %d bytes; the device destroyed %d images",
			x.retired, x.sets, x.poolSets, x.ringOff, x.in, len(x.images.handles))
	}
	return x
}

// requireHeld fails the test unless the device still holds everything of the command buffer in flight:
// the number of the last complete command buffer, the slot with its descriptor sets and its pools, the
// constants, and the retired objects. more is the number of retired objects that joined since.
func (x *flight) requireHeld(what string, more int) {
	x.f.t.Helper()
	d, s := x.d, x.slot
	if d.done != x.done || len(d.inflight) == 0 || d.inflight[0] != s || !s.busy {
		x.f.t.Errorf("%s: done is %d with %d in flight and the slot busy: %t; want %d, the slot in flight, and busy", what, d.done, len(d.inflight), s.busy, x.done)
	}
	if len(s.sets) != x.sets || len(s.pools) == 0 || s.pools[0].sets != x.poolSets {
		x.f.t.Errorf("%s: the slot has %d sets and its pools %+v, want %d sets and %d of the first pool: the device reset a descriptor pool", what, len(s.sets), s.pools, x.sets, x.poolSets)
	}
	if d.ring.cur == nil || d.ring.cur.off != x.ringOff {
		x.f.t.Errorf("%s: the ring starts again, want its %d bytes held", what, x.ringOff)
	}
	if len(d.retired) != x.retired+more || x.freed != 0 || len(x.images.handles) != 0 || d.inflightBytes < x.in {
		x.f.t.Errorf("%s: %d retired objects, %d calls of the retired object, %d destroyed images, and %d bytes in flight; want %d, 0, 0, and at least %d",
			what, len(d.retired), x.freed, len(x.images.handles), d.inflightBytes, x.retired+more, x.in)
	}
}

// requireLost fails the test unless err is the error of the lost device with the text.
func (x *flight) requireLost(what string, err error, text string) {
	x.f.t.Helper()
	lost := x.d.lost
	if err == nil || lost == nil || err.Error() != lost.Error() || !strings.Contains(err.Error(), "the device is lost") || !strings.Contains(err.Error(), text) {
		x.f.t.Errorf("%s: %v, want the error of the lost device with %q; the device has %v", what, err, text, lost)
	}
}

// TestFenceStatusFailure makes vkGetFenceStatus fail with VK_ERROR_OUT_OF_HOST_MEMORY. The error tells
// nothing about the command buffer, which the GPU can still run. So the device is lost, and it frees
// nothing of the command buffer: it does not count the command buffer as complete, it does not reset
// the descriptor pools of the slot, and it calls no retired object. Close then waits for the GPU and
// frees everything.
func TestFenceStatusFailure(t *testing.T) {
	x := newFlight(t)
	d := x.d
	status := newResultHook(t, 0, vkErrorOutOfHostMemory)
	restore := swapProc(t, &d.dev.fn.getFenceStatus, status.addr)
	lost := d.Lost()
	x.requireLost("Lost", lost, "vkGetFenceStatus: VK_ERROR_OUT_OF_HOST_MEMORY")
	x.requireHeld("after the failed query", 0)

	// Each call returns the error, and a lost device asks no fence again.
	x.requireLost("Draw", d.Draw(x.call), "vkGetFenceStatus")
	_, err := d.NewBuffer(gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex})
	x.requireLost("NewBuffer", err, "vkGetFenceStatus")
	if status.calls != 1 {
		t.Errorf("the device asked the fence %d times, want 1", status.calls)
	}
	// A resource that the command buffer uses closes, and it waits with the other objects.
	x.target.Close()
	x.requireHeld("after the close of a target", 1)

	restore()
	d.Close()
	if x.freed != 1 || len(x.images.handles) < 2 {
		t.Errorf("Close called the retired object %d times and destroyed %d images, want 1 and the two targets", x.freed, len(x.images.handles))
	}
}

// TestFenceWaitFailure makes vkWaitForFences fail, or return without the signal, in a read of a texture.
// The read returns the error of the lost device and no texel. Its staging buffer joins the retired
// objects, because the GPU can still write it, and the device frees nothing of the command buffers in
// flight. A later wait fails once and does not loop.
func TestFenceWaitFailure(t *testing.T) {
	for _, c := range []struct {
		name   string
		result vkResult
		text   string
	}{
		{"out of host memory", vkErrorOutOfHostMemory, "vkWaitForFences: VK_ERROR_OUT_OF_HOST_MEMORY"},
		{"no signal", vkTimeout, "before the fence of a command buffer was signaled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newFlight(t)
			d := x.d
			buffers := newDestroyHook(t, d.dev.fn.destroyBuffer)
			swapProc(t, &d.dev.fn.destroyBuffer, buffers.addr)
			wait := newResultHook(t, d.dev.fn.waitForFences, c.result)
			restore := swapProc(t, &d.dev.fn.waitForFences, wait.addr)
			// No fence tells its state before the wait, as for a GPU that still runs the command buffer.
			status := newResultHook(t, 0, vkNotReady)
			restoreStatus := swapProc(t, &d.dev.fn.getFenceStatus, status.addr)

			got, err := x.target.Read(x.target.bounds(), 4*deviceSide)
			if got != nil {
				t.Errorf("Read returned %d bytes with the error %v", len(got), err)
			}
			x.requireLost("Read", err, c.text)
			// The staging buffer of the read is one more retired object, and no buffer is gone.
			x.requireHeld("after the failed wait", 1)
			if len(d.inflight) != 2 || wait.calls != 1 || len(buffers.handles) != 0 {
				t.Errorf("%d command buffers in flight after %d waits, and %d destroyed buffers; want 2, 1, and 0", len(d.inflight), wait.calls, len(buffers.handles))
			}

			// Each wait of the device ends at the first failure.
			x.requireLost("finish", d.finish(), c.text)
			x.requireLost("waitUntilDone", d.waitUntilDone(x.slot.serial), c.text)
			d.flush()
			d.settle()
			x.requireHeld("after more waits", 1)
			if wait.calls != 3 {
				t.Errorf("%d waits after finish and waitUntilDone, want 3", wait.calls)
			}

			restore()
			restoreStatus()
			d.Close()
			if x.freed != 1 || len(buffers.handles) == 0 {
				t.Errorf("Close called the retired object %d times and destroyed %d buffers, want 1 and the staging buffer", x.freed, len(buffers.handles))
			}
		})
	}
}

// TestCloseWithoutIdle closes a device whose fences and whose vkDeviceWaitIdle fail. Nothing tells then
// that the GPU is idle, so Close destroys no object, also not the device: it leaves them. The device is
// closed all the same. With VK_ERROR_DEVICE_LOST, Vulkan ended the commands, and Close destroys each
// object.
func TestCloseWithoutIdle(t *testing.T) {
	t.Run("out of host memory", func(t *testing.T) {
		x := newFlight(t)
		d := x.d
		wait := newResultHook(t, d.dev.fn.waitForFences, vkErrorOutOfHostMemory)
		idle := newResultHook(t, d.dev.fn.deviceWaitIdle, vkErrorOutOfHostMemory)
		restoreWait := swapProc(t, &d.dev.fn.waitForFences, wait.addr)
		restoreIdle := swapProc(t, &d.dev.fn.deviceWaitIdle, idle.addr)
		dev, inst := d.dev, d.inst

		d.Close()
		if d.open || d.Lost() != nil {
			t.Errorf("after Close: open is %t and Lost is %v, want a closed device without an error", d.open, d.Lost())
		}
		if _, err := d.NewBuffer(gpu3d.BufferDesc{Size: 64, Usage: gpu3d.UsageVertex}); !errors.Is(err, errDeviceClosed) {
			t.Errorf("NewBuffer after Close: %v", err)
		}
		if wait.calls != 1 || idle.calls != 1 {
			t.Errorf("Close waited %d times for a fence and %d times for the device, want 1 and 1", wait.calls, idle.calls)
		}
		x.requireHeld("after Close without an idle GPU", 0)
		if dev.handle == 0 || inst.handle == 0 || d.slots[0].pool == 0 || d.layout == 0 || len(d.pipelines) == 0 {
			t.Errorf("Close destroyed objects that the GPU can use: device %#x, instance %#x, command pool %#x, layout %#x, %d pipelines",
				dev.handle, inst.handle, d.slots[0].pool, d.layout, len(d.pipelines))
		}
		// A second Close and the Close of a resource do nothing.
		d.Close()
		x.target.Close()
		x.requireHeld("after a second Close", 0)

		// The test frees what Close left. The hook of the wait did wait, so the GPU is idle.
		restoreWait()
		restoreIdle()
		if dev.handle == 0 {
			t.Fatal("Close destroyed the device")
		}
		if err := dev.waitIdle(); err != nil {
			t.Fatal(err)
		}
		d.release()
		inst.destroy()
		if x.freed != 1 || dev.handle != 0 {
			t.Errorf("the release called the retired object %d times and left the device %#x", x.freed, dev.handle)
		}
	})

	t.Run("device lost", func(t *testing.T) {
		x := newFlight(t)
		d := x.d
		wait := newResultHook(t, d.dev.fn.waitForFences, vkErrorDeviceLost)
		idle := newResultHook(t, d.dev.fn.deviceWaitIdle, vkErrorDeviceLost)
		swapProc(t, &d.dev.fn.waitForFences, wait.addr)
		swapProc(t, &d.dev.fn.deviceWaitIdle, idle.addr)
		dev, inst := d.dev, d.inst
		d.Close()
		if d.open || d.Lost() != nil || dev.handle != 0 || inst.handle != 0 || x.freed != 1 || len(d.retired) != 0 {
			t.Errorf("Close of a lost device: open %t, Lost %v, device %#x, instance %#x, %d calls of the retired object, %d retired objects; want each object destroyed",
				d.open, d.Lost(), dev.handle, inst.handle, x.freed, len(d.retired))
		}
	})
}

// TestInflightBytesWithoutCommands closes two large buffers that one command buffer in flight uses, when
// the device records no command. Their bytes count for that command buffer. The second Close takes the
// bytes above maxTotalPendingBytes, so the device waits for the command buffer, also without a command
// buffer to submit, and the bytes of the closed resources stay at or below the limit.
func TestInflightBytesWithoutCommands(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	desc := f.desc(deviceColorFS)
	desc.Attributes = []gpu3d.Attribute{
		{Slot: 0, Buffer: 0, Format: gpu3d.FormatRG32F},
		{Slot: 1, Buffer: 1, Format: gpu3d.FormatRGB32F},
	}
	p := f.pipeline(desc)
	target := f.target()
	// Each buffer is above the half of the limit, and at or below the limit by itself.
	const size = maxTotalPendingBytes/2 + 4096
	var positions, colors []byte
	for _, v := range [][2]float32{{-1, -1}, {1, -1}, {-1, 1}, {-1, 1}, {1, -1}, {1, 1}} {
		positions = append(positions, floatBytes(v[0], v[1])...)
		colors = append(colors, floatBytes(0, 1, 0)...)
	}
	var large [2]*bufferVulkan
	for i, data := range [][]byte{positions, colors} {
		b, err := d.NewBuffer(gpu3d.BufferDesc{Size: size, Usage: gpu3d.UsageVertex})
		f.must(err)
		large[i] = b.(*bufferVulkan)
		defer b.Close()
		f.must(b.Update(0, data))
	}
	c := f.call(target, p, large[0])
	c.VertexBuffers = []gpu3d.VertexBuffer{{Buffer: large[0], Stride: 8}, {Buffer: large[1], Stride: 12}}
	f.must(d.Draw(c))
	d.flush()
	if d.cb != 0 || len(d.inflight) != 1 || d.inflightBytes != 0 || d.pendingBytes != 0 {
		t.Fatalf("after the submit: command buffer %#x, %d in flight with %d bytes, %d pending bytes", d.cb, len(d.inflight), d.inflightBytes, d.pendingBytes)
	}

	large[0].Close()
	if d.cb != 0 || d.inflightBytes != size || len(d.retired) != 1 {
		t.Fatalf("after the first Close: command buffer %#x, %d bytes in flight, %d retired objects; want 0, %d, and 1", d.cb, d.inflightBytes, size, len(d.retired))
	}
	large[1].Close()
	if total := d.inflightBytes + d.pendingBytes; total > maxTotalPendingBytes {
		t.Errorf("after the second Close: %d bytes of closed resources wait for the GPU, the limit is %d", total, maxTotalPendingBytes)
	}
	if d.cb != 0 || len(d.inflight) != 0 || len(d.retired) != 0 || d.inflightBytes != 0 {
		t.Errorf("after the second Close: command buffer %#x, %d in flight with %d bytes, %d retired objects; want the device to have waited", d.cb, len(d.inflight), d.inflightBytes, len(d.retired))
	}
	f.requireColor("the draw with the closed buffers", target, deviceGreen)
	f.requireIdle("at the end")
}

// TestFlushFailureLosesDevice makes vkFlushMappedMemoryRanges fail for an update in place of an index
// buffer in memory that is not coherent. The mapped bytes then hold the new indexes, and the GPU can see
// the old ones, while the caller takes the update as failed. The device is lost, so no later update of
// bytes next to them shows the bytes to the GPU, and no draw reads the buffer.
func TestFlushFailureLosesDevice(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	p := f.pipeline(f.desc(deviceColorFS))
	vb := f.quad([3]float32{0, 1, 0})
	target := f.target()
	indexes := []byte{0, 0, 1, 0, 2, 0, 3, 0, 4, 0, 5, 0, 0, 0, 0, 0}
	ib := f.buffer(indexes, gpu3d.UsageIndex)
	c := f.call(target, p, vb)
	c.IndexBuffer, c.IndexSize = ib, 2
	f.must(d.Draw(c))
	f.requireColor("the indexed draw", target, deviceGreen)
	if d.inUse(ib.used) {
		t.Fatal("the index buffer is in use after the read")
	}

	// The memory of lavapipe is coherent, which needs no flush. The test takes the block of the buffer as
	// memory that is not coherent, for which a flush of a range of whole atoms is valid too.
	block := ib.al.block
	coherent := block.coherent
	block.coherent = false
	defer func() { block.coherent = coherent }()
	flush := newResultHook(t, 0, vkErrorOutOfHostMemory)
	restore := swapProc(t, &d.dev.fn.flushMappedMemoryRanges, flush.addr)

	err := ib.Update(0, []byte{5, 0})
	restore()
	lost := d.Lost()
	if err == nil || lost == nil || err.Error() != lost.Error() || !strings.Contains(err.Error(), "the device is lost") ||
		!strings.Contains(err.Error(), "vkFlushMappedMemoryRanges: VK_ERROR_OUT_OF_HOST_MEMORY") || flush.calls != 1 {
		t.Fatalf("Update with a failed flush = %v after %d flushes, Lost = %v; want the error of a lost device", err, flush.calls, lost)
	}
	// The flush works again. An update of the next bytes would show the index of the failed update too.
	if err := ib.Update(2, []byte{4, 0}); err == nil || err.Error() != lost.Error() {
		t.Errorf("Update of the next bytes after the failed flush: %v, want %v", err, lost)
	}
	if err := ib.Update(0, []byte{0, 0}); err == nil || err.Error() != lost.Error() {
		t.Errorf("Update of the same bytes after the failed flush: %v, want %v", err, lost)
	}
	if err := d.Draw(c); err == nil || err.Error() != lost.Error() {
		t.Errorf("Draw with the index buffer after the failed flush: %v, want %v", err, lost)
	}
	if _, err := target.Read(image.Rect(0, 0, 1, 1), 4); err == nil || err.Error() != lost.Error() {
		t.Errorf("Read after the failed flush: %v, want %v", err, lost)
	}
	if flush.calls != 1 {
		t.Errorf("the device flushed %d times, want 1", flush.calls)
	}
}

// TestValidationErrorsLog checks ValidationErrors and ValidationEnabled with a log that the test fills,
// without Vulkan: an error of the layer is one line, a warning is none, a read keeps the errors, and a
// closed device returns the errors that the log had at the end of Close.
func TestValidationErrorsLog(t *testing.T) {
	plain := &DeviceVulkan{inst: &instance{}, open: true}
	if plain.ValidationEnabled() || plain.ValidationErrors() != nil {
		t.Errorf("a device without the layer: enabled %t, errors %q", plain.ValidationEnabled(), plain.ValidationErrors())
	}
	plain.Close()
	if plain.open || plain.ValidationErrors() != nil {
		t.Errorf("a closed device without the layer: open %t, errors %q", plain.open, plain.ValidationErrors())
	}

	log := &validationLog{}
	d := &DeviceVulkan{inst: &instance{validation: true, log: log}, open: true}
	if !d.ValidationEnabled() || d.ValidationErrors() != nil {
		t.Fatalf("a device with an empty log: enabled %t, errors %q", d.ValidationEnabled(), d.ValidationErrors())
	}
	log.record(validationMessage{severity: vkDebugUtilsMessageSeverityWarningBitEXT, id: "WARNING-test", text: "a warning"})
	if errs := d.ValidationErrors(); errs != nil {
		t.Errorf("a warning is the error %q", errs)
	}
	log.record(validationMessage{severity: vkDebugUtilsMessageSeverityErrorBitEXT, id: "VUID-test-synthetic", text: "a synthetic\n\terror"})
	want := []string{"error [VUID-test-synthetic]: a synthetic error"}
	for range 2 {
		if errs := d.ValidationErrors(); !slices.Equal(errs, want) {
			t.Errorf("ValidationErrors = %q, want %q", errs, want)
		}
	}
	// A read of the device leaves the log to assertNoValidationErrors.
	if errs, n := log.takeErrors(); n != 1 || len(errs) != 1 {
		t.Errorf("the log has %d errors after ValidationErrors, want 1", n)
	}
	if errs := d.ValidationErrors(); errs != nil {
		t.Errorf("ValidationErrors after the log was emptied: %q", errs)
	}

	// The log keeps the text of maxValidationMessages errors and counts the other ones.
	for i := range maxValidationMessages + 3 {
		log.record(validationMessage{severity: vkDebugUtilsMessageSeverityErrorBitEXT, id: "VUID-test-many", text: fmt.Sprint("error ", i)})
	}
	errs := d.ValidationErrors()
	if len(errs) != maxValidationMessages+1 || errs[0] != "error [VUID-test-many]: error 0" || errs[maxValidationMessages] != "3 more errors of the validation layer" {
		t.Fatalf("%d lines for %d errors, the first %q and the last %q", len(errs), maxValidationMessages+3, errs[0], errs[len(errs)-1])
	}

	// Close keeps the errors, and an error after Close is not one of the device.
	d.Close()
	if d.open || !slices.Equal(d.ValidationErrors(), errs) {
		t.Errorf("after Close: open %t and %d lines, want the %d lines of the log", d.open, len(d.ValidationErrors()), len(errs))
	}
	log.takeErrors()
	log.record(validationMessage{severity: vkDebugUtilsMessageSeverityErrorBitEXT, id: "VUID-test-late", text: "late"})
	if !slices.Equal(d.ValidationErrors(), errs) {
		t.Errorf("after Close and a change of the log: %d lines, want the %d lines at the end of Close", len(d.ValidationErrors()), len(errs))
	}
}

// TestDeviceValidationErrors checks that an error of the validation layer for a command of the device is
// an error of ValidationErrors, before and after Close. A GPU test of the package virgl reads the
// method, so a command of the decoder that breaks a rule of Vulkan fails that test.
func TestDeviceValidationErrors(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.d
	if !d.ValidationEnabled() {
		if d.ValidationErrors() != nil {
			t.Errorf("a device without the layer has the errors %q", d.ValidationErrors())
		}
		unavailable(t, "the test needs %s", validationLayerName)
	}
	if errs := d.ValidationErrors(); errs != nil {
		t.Fatalf("a new device has the validation errors %q", errs)
	}
	f.must(d.commands())
	d.dev.cmdSetViewport(d.cb, &vkViewport{width: 0, height: 1, maxDepth: 1})
	before := d.ValidationErrors()
	if len(before) == 0 || !strings.HasPrefix(before[0], "error [") {
		t.Fatalf("ValidationErrors after a viewport of the width 0: %q", before)
	}
	d.Close()
	after := d.ValidationErrors()
	if len(after) < len(before) || after[0] != before[0] {
		t.Errorf("ValidationErrors after Close: %q, want the errors before Close first: %q", after, before)
	}
	// The cleanup of the test fails for each error that is left in the log.
	d.inst.log.takeErrors()
}

// sufficientDevice returns the description of a device that has exactly what the package needs, for a
// test of check without Vulkan.
func sufficientDevice() *physicalDeviceInfo {
	p := &physicalDeviceInfo{
		name:                   "test device",
		apiVersion:             vkAPIVersion1_3,
		extensions:             []string{vertexAttributeDivisorKHRExtension, primitiveTopologyListRestartExtension},
		maxVertexAttribDivisor: minVertexAttribDivisor,
		queueFamilies:          []vkQueueFamilyProperties{{queueFlags: vkQueueGraphicsBit, queueCount: 1}},
	}
	p.features13.dynamicRendering, p.features13.synchronization2, p.features13.shaderDemoteToHelperInvocation = vkTrue, vkTrue, vkTrue
	p.features.robustBufferAccess, p.features.fullDrawIndexUint32 = vkTrue, vkTrue
	p.properties12.shaderSignedZeroInfNanPreserveFloat32 = vkTrue
	p.divisorFeatures.vertexAttributeInstanceRateDivisor = vkTrue
	p.listRestartFeatures.primitiveTopologyListRestart = vkTrue
	l := &p.properties.limits
	l.maxImageDimension2D, l.maxFramebufferWidth, l.maxFramebufferHeight = minImageDimension2D, minImageDimension2D, minImageDimension2D
	l.maxViewportDimensions = [2]uint32{minImageDimension2D, minImageDimension2D}
	l.maxUniformBufferRange, l.maxBoundDescriptorSets = minUniformBufferRange, minBoundDescriptorSets
	l.maxPerStageDescriptorSamplers, l.maxPerStageDescriptorSampledImages = minPerStageSamplers, minPerStageSamplers
	l.maxDescriptorSetUniformBuffersDynamic = minDynamicUniformBuffers
	l.maxVertexInputBindings, l.maxVertexInputAttributes = minVertexInputBindings, minVertexInputBindings
	l.maxVertexInputAttributeOffset, l.maxVertexInputBindingStride = minVertexInputAttributeOffset, minVertexInputBindingStride
	return p
}

// TestDivisorLimit checks the smallest maxVertexAttribDivisor of a device: 65536, which is the largest
// divisor that the decoder passes on and that gpu3d accepts. A device with 65535 would take each pipeline
// but the one with that divisor, so the package does not open it.
func TestDivisorLimit(t *testing.T) {
	if minVertexAttribDivisor != 1<<16 {
		t.Fatalf("minVertexAttribDivisor is %d, want 65536, the largest Attribute.Divisor of gpu3d", minVertexAttribDivisor)
	}
	largest := gpu3d.Attribute{Format: gpu3d.FormatRG32F, Divisor: minVertexAttribDivisor}
	if err := largest.Validate(); err != nil {
		t.Errorf("gpu3d refuses the divisor %d: %v", minVertexAttribDivisor, err)
	}
	largest.Divisor++
	if err := largest.Validate(); err == nil {
		t.Errorf("gpu3d accepts the divisor %d, so the device needs a larger limit", largest.Divisor)
	}

	p := sufficientDevice()
	if err := p.check(); err != nil {
		t.Fatalf("a device with maxVertexAttribDivisor 65536: %v", err)
	}
	p.maxVertexAttribDivisor = 65535
	err := p.check()
	if err == nil || !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "maxVertexAttribDivisor is 65535 and must be at least 65536") {
		t.Errorf("a device with maxVertexAttribDivisor 65535: %v", err)
	}
	p.maxVertexAttribDivisor = 1<<32 - 1
	if err := p.check(); err != nil {
		t.Errorf("a device with the largest maxVertexAttribDivisor: %v", err)
	}
}

// TestDepthFilterOfSampler checks the test of a draw that reads a depth texture on a device that cannot
// filter its depth format. The filters that count are those of the sampler that the device creates, see
// samplerKeyOf: a range of the level of detail selects one of the two filters of a texture with one
// level, and a linear filter that it never selects does not refuse the draw. The test needs no Vulkan.
func TestDepthFilterOfSampler(t *testing.T) {
	d := &DeviceVulkan{name: "test device", dev: &device{info: &physicalDeviceInfo{}}}
	d.dev.info.properties.limits.maxSamplerLodBias = 16
	depth := &textureVulkan{dev: d, desc: gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatD24S8, Usage: gpu3d.UsageDepthStencil | gpu3d.UsageSampled}}
	color := &textureVulkan{dev: d, desc: gpu3d.TextureDesc{Width: 4, Height: 4, Format: gpu3d.FormatRGBA8, Usage: gpu3d.UsageSampled}}
	const nearest, linear = gpu3d.FilterNearest, gpu3d.FilterLinear
	for _, c := range []struct {
		name    string
		sampler gpu3d.SamplerDesc
		refused bool
	}{
		{"nearest", gpu3d.SamplerDesc{MinFilter: nearest, MagFilter: nearest, MaxLOD: 4}, false},
		{"linear", gpu3d.SamplerDesc{MinFilter: linear, MagFilter: linear}, true},
		// A level of detail at or below 0 reads with the magnification filter only.
		{"min linear, mag nearest, MaxLOD 0", gpu3d.SamplerDesc{MinFilter: linear, MagFilter: nearest, MaxLOD: 0}, false},
		{"min nearest, mag linear, MaxLOD 0", gpu3d.SamplerDesc{MinFilter: nearest, MagFilter: linear, MaxLOD: 0}, true},
		// A level of detail above 0 reads with the minification filter only.
		{"min nearest, mag linear, MinLOD 1", gpu3d.SamplerDesc{MinFilter: nearest, MagFilter: linear, MinLOD: 1, MaxLOD: 4}, false},
		{"min linear, mag nearest, MinLOD 1", gpu3d.SamplerDesc{MinFilter: linear, MagFilter: nearest, MinLOD: 1, MaxLOD: 4}, true},
		// A range around 0 reads with both.
		{"min linear, mag nearest, LOD 0 to 4", gpu3d.SamplerDesc{MinFilter: linear, MagFilter: nearest, MaxLOD: 4}, true},
		{"min nearest, mag linear, LOD 0 to 4", gpu3d.SamplerDesc{MinFilter: nearest, MagFilter: linear, MaxLOD: 4}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := c.sampler.Validate(); err != nil {
				t.Fatalf("the sampler of the test: %v", err)
			}
			for _, canFilter := range []bool{false, true} {
				d.depthLinear = canFilter
				var out stageBinding
				err := d.openTextures("DrawCall.FSTextures", []gpu3d.TextureBinding{{Texture: depth, Sampler: c.sampler}, {Texture: color, Sampler: c.sampler}}, nil, nil, &out)
				refused := c.refused && !canFilter
				switch {
				case refused && (err == nil || !strings.Contains(err.Error(), "DrawCall.FSTextures[0].Sampler has a linear filter")):
					t.Errorf("a device that filters depth: %t: the error is %v, want a refusal of the linear filter", canFilter, err)
				case !refused && (err != nil || out.textures[0] != depth || out.textures[1] != color):
					t.Errorf("a device that filters depth: %t: the error is %v, want the two textures", canFilter, err)
				}
			}
		})
	}
}
