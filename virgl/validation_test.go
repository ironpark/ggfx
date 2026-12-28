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

package virgl

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
)

// validatedDevice is the part of a device that runs a validation layer: the Vulkan device of Linux has
// it. The test suite of the device itself reads the log of the layer, and the GPU tests of this package
// are another test binary, so they read the errors through the device.
type validatedDevice interface {
	// ValidationErrors returns each error of the layer for the device, also the errors of its Close.
	ValidationErrors() []string
	// ValidationEnabled reports whether the layer runs for the device.
	ValidationEnabled() bool
}

// errorReporter is the part of testing.TB that checkValidation needs, so a test can read what it reports.
type errorReporter interface {
	Helper()
	Errorf(format string, args ...any)
}

// checkValidation fails the test for each error that the validation layer reported for d. A GPU test calls
// it after Close of the device, because the layer reports an object that the device did not destroy at the
// destruction of the device. A command that draws the right texels and breaks a rule of the API fails the
// test through it. A device without a validation layer has no error.
func checkValidation(t errorReporter, d gpu3d.Device) {
	t.Helper()
	v, ok := d.(validatedDevice)
	if !ok {
		return
	}
	for _, e := range v.ValidationErrors() {
		t.Errorf("validation layer of the device: %s", e)
	}
}

// requireValidation fails the test when the environment asked for the validation layer of Vulkan and the
// device d does not run it, so a run with the layer cannot pass because the layer did not start.
func requireValidation(t errorReporter, d gpu3d.Device) {
	t.Helper()
	if os.Getenv("GGFX_VIRGL_VULKAN_VALIDATION") != "1" {
		return
	}
	if v, ok := d.(validatedDevice); !ok || !v.ValidationEnabled() {
		t.Errorf("GGFX_VIRGL_VULKAN_VALIDATION is 1 and the device %T does not run the validation layer", d)
	}
}

// closeChecked closes the device d at the end of the test and then checks the validation layer, see
// checkValidation.
func closeChecked(t *testing.T, d gpu3d.Device) {
	t.Helper()
	requireValidation(t, d)
	t.Cleanup(func() {
		d.Close()
		checkValidation(t, d)
	})
}

// closeDecoderChecked closes the decoder dec of NewDeviceDecoder at the end of the test and then checks the
// validation layer of its device. The cleanups of a test run in the reverse order, so the siblings that
// the test makes later are closed before, and the last Close of the family closed the device.
func closeDecoderChecked(t *testing.T, dec *Decoder) {
	t.Helper()
	requireValidation(t, dec.dev)
	t.Cleanup(func() {
		dec.Close()
		checkValidation(t, dec.dev)
	})
}

// reportLog is an errorReporter that keeps the errors.
type reportLog struct{ errors []string }

func (r *reportLog) Helper() {}

func (r *reportLog) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

// layerDevice is a device with a validation layer that has the errors errs, of which closeErrs appear
// with Close, as the report of an object that a device did not destroy does.
type layerDevice struct {
	*fakeDevice
	enabled   bool
	closed    bool
	errs      []string
	closeErrs []string
}

func (d *layerDevice) Close() { d.closed = true }

func (d *layerDevice) ValidationEnabled() bool { return d.enabled }

func (d *layerDevice) ValidationErrors() []string {
	if d.closed {
		return append(append([]string{}, d.errs...), d.closeErrs...)
	}
	return d.errs
}

// TestCheckValidation verifies the check of the validation layer that each GPU test of the package runs at
// its end. A synthetic error of the layer fails the test, also one that only the Close of the device
// reports, and a device without a layer or without an error does not.
func TestCheckValidation(t *testing.T) {
	const vuid = "error [VUID-vkCmdDraw-None-synthetic]: a synthetic error"
	const leak = "error [VUID-vkDestroyDevice-device-05137]: a synthetic object was not destroyed"

	var clean reportLog
	checkValidation(&clean, newFakeDevice())
	checkValidation(&clean, &layerDevice{fakeDevice: newFakeDevice(), enabled: true})
	if len(clean.errors) != 0 {
		t.Errorf("a device without an error of the layer failed the test: %q", clean.errors)
	}

	var failed reportLog
	checkValidation(&failed, &layerDevice{fakeDevice: newFakeDevice(), enabled: true, errs: []string{vuid}})
	if len(failed.errors) != 1 || !strings.Contains(failed.errors[0], vuid) {
		t.Errorf("a synthetic error of the layer gave the test errors %q, want one with %q", failed.errors, vuid)
	}

	// The cleanup of a GPU test closes the device first, so it also finds the errors of the destruction.
	dev := &layerDevice{fakeDevice: newFakeDevice(), enabled: true, errs: []string{vuid}, closeErrs: []string{leak}}
	var atClose reportLog
	dev.Close()
	checkValidation(&atClose, dev)
	if len(atClose.errors) != 2 || !strings.Contains(atClose.errors[0], vuid) || !strings.Contains(atClose.errors[1], leak) {
		t.Errorf("the errors after Close gave the test errors %q, want %q and %q", atClose.errors, vuid, leak)
	}

}

// TestRequireValidation verifies that a run that asks for the validation layer fails with a device that
// does not run it.
func TestRequireValidation(t *testing.T) {
	with := &layerDevice{fakeDevice: newFakeDevice(), enabled: true}
	without := &layerDevice{fakeDevice: newFakeDevice()}
	for _, c := range []struct {
		name  string
		env   string
		dev   gpu3d.Device
		fails bool
	}{
		{"not asked, no layer", "", newFakeDevice(), false},
		{"not asked, layer off", "0", without, false},
		{"asked, layer on", "1", with, false},
		{"asked, layer off", "1", without, true},
		{"asked, no layer", "1", newFakeDevice(), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GGFX_VIRGL_VULKAN_VALIDATION", c.env)
			var log reportLog
			requireValidation(&log, c.dev)
			if got := len(log.errors) != 0; got != c.fails {
				t.Errorf("the test failed: %t with %q, want %t", got, log.errors, c.fails)
			}
		})
	}
}
