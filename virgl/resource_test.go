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
	"errors"
	"fmt"
	"image"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/virgl/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/internal/tgsi"
	"github.com/ironpark/ggfx/virgl/proto"
	"github.com/ironpark/ggfx/virgl/vtest"
)

// errFake is the cause of each device call that a test makes fail.
var errFake = errors.New("fake failure")

// fakeDevice implements gpu3d.Device. It records each call as one line of calls.
type fakeDevice struct {
	calls    []string        // one line for each call, in order
	fail     map[string]bool // calls that return errFake, such as "new-texture"
	readOut  []byte          // bytes that Read returns when not nil
	buffers  int             // buffers created so far
	textures int             // textures created so far
	lost     error           // the result of Lost, nil for a device that works

	lang        gpu3d.ShaderLanguage        // the result of ShaderLanguage, HLSL by default
	texBytes    func(gpu3d.TextureDesc) int // the result of TextureMemoryBytes, nil for desc.MemoryBytes()
	boundsCheck bool                        // the result of RequiresVertexBoundsCheck
}

var _ gpu3d.Device = (*fakeDevice)(nil)

func newFakeDevice() *fakeDevice {
	return &fakeDevice{fail: make(map[string]bool)}
}

func (d *fakeDevice) record(format string, args ...any) {
	d.calls = append(d.calls, fmt.Sprintf(format, args...))
}

// failure returns an error that wraps errFake when the test makes the call op fail.
func (d *fakeDevice) failure(op string) error {
	if d.fail[op] {
		return fmt.Errorf("%s: %w", op, errFake)
	}
	return nil
}

func (d *fakeDevice) AdapterName() string { return "fake" }

func (d *fakeDevice) NewBuffer(desc gpu3d.BufferDesc) (gpu3d.Buffer, error) {
	d.record("new-buffer %+v", desc)
	if err := d.failure("new-buffer"); err != nil {
		return nil, err
	}
	d.buffers++
	return &fakeBuffer{dev: d, name: fmt.Sprintf("buffer%d", d.buffers)}, nil
}

func (d *fakeDevice) NewTexture(desc gpu3d.TextureDesc) (gpu3d.Texture, error) {
	d.record("new-texture %+v", desc)
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	if err := d.failure("new-texture"); err != nil {
		return nil, err
	}
	d.textures++
	return &fakeTexture{dev: d, name: fmt.Sprintf("texture%d", d.textures)}, nil
}

func (d *fakeDevice) NewPipeline(gpu3d.PipelineDesc) (gpu3d.Pipeline, error) {
	return nil, errors.New("fake: NewPipeline is not used")
}

func (d *fakeDevice) Draw(gpu3d.DrawCall) error {
	return errors.New("fake: Draw is not used")
}

// CopyTexture validates c and records the source, the source rectangle, the destination, the destination
// origin, and the flip. The failure "copy" makes the call fail.
func (d *fakeDevice) CopyTexture(c gpu3d.TextureCopy) error {
	if err := c.Validate(); err != nil {
		return err
	}
	d.record("copy %s rect=%v to %s at=%v flip=%t", fakeName(c.Src), c.SrcRect, fakeName(c.Dst), c.DstOrigin, c.FlipY)
	return d.failure("copy")
}

// fakeName returns the name of a texture of fakeDevice, or the type of any other texture.
func fakeName(tex gpu3d.Texture) string {
	if t, ok := tex.(*fakeTexture); ok {
		return t.name
	}
	return fmt.Sprintf("%T", tex)
}

// ShaderLanguage returns the language that the test set, HLSL by default.
func (d *fakeDevice) ShaderLanguage() gpu3d.ShaderLanguage { return d.lang }

// TextureMemoryBytes returns the estimate of texBytes when the test set it, or the estimate of gpu3d.
func (d *fakeDevice) TextureMemoryBytes(desc gpu3d.TextureDesc) int {
	if d.texBytes != nil {
		return d.texBytes(desc)
	}
	return desc.MemoryBytes()
}

// RequiresVertexBoundsCheck returns the flag that the test set, false by default.
func (d *fakeDevice) RequiresVertexBoundsCheck() bool { return d.boundsCheck }

// Lost returns the loss that the test set, or nil.
func (d *fakeDevice) Lost() error { return d.lost }

func (d *fakeDevice) Close() { d.record("device close") }

// fakeBuffer is a buffer of fakeDevice.
type fakeBuffer struct {
	dev  *fakeDevice
	name string
}

func (b *fakeBuffer) Update(off int, p []byte) error {
	b.dev.record("%s update off=%d data=% x", b.name, off, p)
	return b.dev.failure("buffer-update")
}

func (b *fakeBuffer) Close() { b.dev.record("%s close", b.name) }

// fakeTexture is a texture of fakeDevice.
type fakeTexture struct {
	dev  *fakeDevice
	name string
}

func (t *fakeTexture) Update(r image.Rectangle, p []byte, stride int) error {
	t.dev.record("%s update rect=%v stride=%d len=%d", t.name, r, stride, len(p))
	return t.dev.failure("texture-update")
}

// Clear records the color of the call.
func (t *fakeTexture) Clear(c [4]float32) error {
	t.dev.record("%s clear %v", t.name, c)
	return t.dev.failure("texture-clear")
}

// ClearDepthStencil records the parts and the values of the call.
func (t *fakeTexture) ClearDepthStencil(c gpu3d.DepthStencilClear) error {
	t.dev.record("%s clear-depth-stencil %+v", t.name, c)
	return t.dev.failure("texture-clear-depth-stencil")
}

// Read returns the bytes that the test prepared, or zeros of the wanted length.
func (t *fakeTexture) Read(r image.Rectangle, stride int) ([]byte, error) {
	t.dev.record("%s read rect=%v stride=%d", t.name, r, stride)
	if err := t.dev.failure("texture-read"); err != nil {
		return nil, err
	}
	if t.dev.readOut != nil {
		return t.dev.readOut, nil
	}
	return make([]byte, stride*r.Dy()), nil
}

func (t *fakeTexture) Close() { t.dev.record("%s close", t.name) }

// newTestTable returns an empty table on a fake device. The table closes when the test ends.
func newTestTable(t *testing.T) (*resourceTable, *fakeDevice) {
	t.Helper()
	dev := newFakeDevice()
	tbl := newResourceTable(dev)
	t.Cleanup(tbl.close)
	return tbl, dev
}

// wantCalls fails the test when the calls of dev differ from want.
func wantCalls(t *testing.T, dev *fakeDevice, want ...string) {
	t.Helper()
	if !slices.Equal(dev.calls, want) {
		t.Fatalf("device calls:\n got %q\nwant %q", dev.calls, want)
	}
}

// wantErr fails the test when err does not start with "virgl: " or does not hold want.
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error is nil, want text %q", want)
	}
	if !strings.HasPrefix(err.Error(), "virgl: ") || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q, want the prefix %q and the text %q", err.Error(), "virgl: ", want)
	}
}

// mustCreate creates a resource and fails the test on an error.
func mustCreate(t *testing.T, tbl *resourceTable, a vtest.ResourceArgs) {
	t.Helper()
	if err := tbl.create(a); err != nil {
		t.Fatalf("create %d: %v", a.Handle, err)
	}
}

// mustPut writes data and fails the test on an error.
func mustPut(t *testing.T, tbl *resourceTable, x vtest.Transfer, data []byte) {
	t.Helper()
	if err := tbl.put(x, data); err != nil {
		t.Fatalf("put of handle %d at x %d: %v", x.Handle, x.X, err)
	}
}

// mustGet reads a transfer and fails the test on an error.
func mustGet(t *testing.T, tbl *resourceTable, x vtest.Transfer) []byte {
	t.Helper()
	got, err := tbl.get(x)
	if err != nil {
		t.Fatalf("get of handle %d at x %d: %v", x.Handle, x.X, err)
	}
	return got
}

// texArgs returns the arguments of a 2D texture with bind 10 (render target and sampler view).
func texArgs(handle, format, width, height uint32) vtest.ResourceArgs {
	return vtest.ResourceArgs{
		Handle: handle, Target: proto.TargetTexture2D, Format: format,
		Bind:  proto.BindRenderTarget | proto.BindSamplerView,
		Width: width, Height: height, Depth: 1, ArraySize: 1,
	}
}

// bufArgs returns the arguments of a buffer of width bytes with bind 16 (vertex buffer).
func bufArgs(handle, width uint32) vtest.ResourceArgs {
	return vtest.ResourceArgs{
		Handle: handle, Target: proto.TargetBuffer, Format: proto.FormatR8Unorm,
		Bind: proto.BindVertexBuffer, Width: width, Height: 1, Depth: 1, ArraySize: 1,
	}
}

// depthArgs returns the arguments of a depth record of width x height texels with format 18.
func depthArgs(handle, width, height uint32) vtest.ResourceArgs {
	return vtest.ResourceArgs{
		Handle: handle, Target: proto.TargetTexture2D, Format: proto.FormatZ32Float,
		Bind: proto.BindDepthStencil, Width: width, Height: height, Depth: 1, ArraySize: 1,
	}
}

// bufBox returns the transfer of w bytes at x of buffer handle.
func bufBox(handle, x, w uint32) vtest.Transfer {
	return vtest.Transfer{Handle: handle, X: x, W: w, H: 1, D: 1, Size: w}
}

// rgbaTexture is the device call that creates a texture of format 67 and bind 10.
func rgbaTexture(w, h int) string {
	return fmt.Sprintf("new-texture %+v", gpu3d.TextureDesc{
		Width: w, Height: h, Format: gpu3d.FormatRGBA8,
		Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled,
	})
}

// vertexBuffer is the device call that creates a buffer of n bytes for vertex and index use.
func vertexBuffer(n int) string {
	return fmt.Sprintf("new-buffer %+v", gpu3d.BufferDesc{Size: n, Usage: gpu3d.UsageVertex | gpu3d.UsageIndex})
}

func TestResourceCreateDescriptors(t *testing.T) {
	colors := []struct {
		format uint32
		want   gpu3d.Format
		texel  int64 // bytes of one texel
	}{
		{proto.FormatB8G8R8A8Unorm, gpu3d.FormatBGRA8, 4},
		{proto.FormatB8G8R8X8Unorm, gpu3d.FormatBGRX8, 4},
		{proto.FormatR8G8B8A8Unorm, gpu3d.FormatRGBA8, 4},
		{proto.FormatR8G8B8X8Unorm, gpu3d.FormatRGBX8, 4},
		{proto.FormatR8Unorm, gpu3d.FormatR8, 1},
		{proto.FormatR16G16B16A16Float, gpu3d.FormatRGBA16F, 8},
	}
	binds := []struct {
		bind  uint32
		usage gpu3d.Usage
	}{
		{proto.BindRenderTarget | proto.BindSamplerView, gpu3d.UsageRenderTarget | gpu3d.UsageSampled},
		{proto.BindRenderTarget, gpu3d.UsageRenderTarget},
		{proto.BindSamplerView, gpu3d.UsageSampled},
		{0, gpu3d.UsageSampled},
		{proto.BindVertexBuffer, gpu3d.UsageSampled},
	}
	for _, c := range colors {
		for _, b := range binds {
			t.Run(fmt.Sprintf("format %d bind %d", c.format, b.bind), func(t *testing.T) {
				tbl, dev := newTestTable(t)
				a := texArgs(1, c.format, 300, 129) // 3 x 2 tiles
				a.Bind = b.bind
				mustCreate(t, tbl, a)
				wantCalls(t, dev, fmt.Sprintf("new-texture %+v", gpu3d.TextureDesc{
					Width: 300, Height: 129, Format: c.want, Usage: b.usage,
				}))
				r := tbl.items[1]
				if r.kind != kindTexture || r.tex == nil {
					t.Fatalf("record kind %d, texture %v; want a texture with a GPU object", r.kind, r.tex)
				}
				if tbl.total != 384*256*c.texel {
					t.Fatalf("total %d, want %d", tbl.total, 384*256*c.texel)
				}
			})
		}
	}
}

func TestResourceCreateRecorded(t *testing.T) {
	tbl, dev := newTestTable(t)
	// RES_CREATE of handles 1 and 2 in the recorded triangle stream.
	mustCreate(t, tbl, vtest.ResourceArgs{Handle: 1, Target: 2, Format: 67, Bind: 10, Width: 64, Height: 64, Depth: 1, ArraySize: 1, LastLevel: 0, Samples: 0})
	mustCreate(t, tbl, vtest.ResourceArgs{Handle: 2, Target: 0, Format: 64, Bind: 16, Width: 60, Height: 1, Depth: 1, ArraySize: 1})
	wantCalls(t, dev, rgbaTexture(64, 64))

	// TRANSFER_PUT of handle 2: stride 60, box 0,0,0 60x1x1, 60 bytes. The buffer makes no GPU call yet.
	data := make([]byte, 60)
	for i := range data {
		data[i] = byte(i)
	}
	mustPut(t, tbl, vtest.Transfer{Handle: 2, Level: 0, Stride: 60, W: 60, H: 1, D: 1, Size: 60}, data)
	wantCalls(t, dev, rgbaTexture(64, 64))

	// Five TRANSFER_GET messages of handle 1: stride 256, box x,y,0 1x1x1, 4 bytes.
	dev.readOut = []byte{51, 102, 153, 255}
	want := []string{rgbaTexture(64, 64)}
	for _, p := range [][2]uint32{{2, 2}, {32, 20}, {16, 12}, {48, 12}, {32, 44}} {
		got := mustGet(t, tbl, vtest.Transfer{Handle: 1, Stride: 256, X: p[0], Y: p[1], W: 1, H: 1, D: 1, Size: 4})
		if !slices.Equal(got, dev.readOut) {
			t.Fatalf("TRANSFER_GET at %v: got %v, want %v", p, got, dev.readOut)
		}
		want = append(want, fmt.Sprintf("texture1 read rect=(%d,%d)-(%d,%d) stride=4", p[0], p[1], p[0]+1, p[1]+1))
	}
	wantCalls(t, dev, want...)

	if got := mustGet(t, tbl, vtest.Transfer{Handle: 2, Stride: 60, W: 60, H: 1, D: 1, Size: 60}); !slices.Equal(got, data) {
		t.Fatalf("buffer read back %v, want %v", got, data)
	}
	if tbl.total != 128*128*4+60 {
		t.Fatalf("total %d, want %d", tbl.total, 128*128*4+60)
	}
}

func TestResourceCreateErrors(t *testing.T) {
	tests := []struct {
		name string
		args vtest.ResourceArgs
		want string // text that the error holds
	}{
		{"handle 0", texArgs(0, 67, 4, 4), "resource 0"},
		{"target 1", vtest.ResourceArgs{Handle: 5, Target: 1, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 1}, "target 1"},
		{"target 3", vtest.ResourceArgs{Handle: 5, Target: 3, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 1}, "target 3"},
		{"format 3", texArgs(5, 3, 4, 4), "format 3"},
		{"format 17", texArgs(5, 17, 4, 4), "format 17"},
		{"format 22", texArgs(5, 22, 4, 4), "format 22"},
		{"format 94 above 256 MiB", texArgs(5, 94, 8192, 8192), "texture is 536870912 bytes, the limit is 268435456"},
		{"format 66", texArgs(5, 66, 4, 4), "format 66"},
		{"format 200", texArgs(5, 200, 4, 4), "format 200"},
		{"format 0xffffffff", texArgs(5, 0xffffffff, 4, 4), "format 4294967295"},
		{"width 0", texArgs(5, 67, 0, 4), "width 0"},
		{"height 0", texArgs(5, 67, 4, 0), "height 0"},
		{"width 8193", texArgs(5, 67, 8193, 4), "width 8193"},
		{"height 8193", texArgs(5, 67, 4, 8193), "height 8193"},
		{"depth 2", vtest.ResourceArgs{Handle: 5, Target: 2, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 2, ArraySize: 1}, "depth 2"},
		{"array 2", vtest.ResourceArgs{Handle: 5, Target: 2, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 2}, "array size 2"},
		{"last level 1", vtest.ResourceArgs{Handle: 5, Target: 2, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 1, LastLevel: 1}, "last level 1"},
		{"samples 4", vtest.ResourceArgs{Handle: 5, Target: 2, Format: 67, Bind: 10, Width: 4, Height: 4, Depth: 1, ArraySize: 1, Samples: 4}, "samples 4"},
		{"buffer format 67", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 67, Bind: 16, Width: 8, Height: 1, Depth: 1, ArraySize: 1}, "format 67"},
		{"buffer width 0", bufArgs(5, 0), "width 0"},
		{"buffer width 256 MiB + 1", bufArgs(5, 1<<28+1), "width 268435457"},
		{"buffer width 0xffffffff", bufArgs(5, 0xffffffff), "width 4294967295"},
		{"buffer height 2", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 64, Bind: 16, Width: 8, Height: 2, Depth: 1, ArraySize: 1}, "height 2"},
		{"buffer depth 2", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 64, Bind: 16, Width: 8, Height: 1, Depth: 2, ArraySize: 1}, "depth 2"},
		{"buffer array 2", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 64, Bind: 16, Width: 8, Height: 1, Depth: 1, ArraySize: 2}, "array size 2"},
		{"buffer last level 1", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 64, Bind: 16, Width: 8, Height: 1, Depth: 1, ArraySize: 1, LastLevel: 1}, "last level 1"},
		{"buffer samples 4", vtest.ResourceArgs{Handle: 5, Target: 0, Format: 64, Bind: 16, Width: 8, Height: 1, Depth: 1, ArraySize: 1, Samples: 4}, "samples 4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tbl, dev := newTestTable(t)
			wantErr(t, tbl.create(tc.args), tc.want)
			if len(tbl.items) != 0 || tbl.total != 0 {
				t.Fatalf("table holds %d records and total %d after a refused create", len(tbl.items), tbl.total)
			}
			wantCalls(t, dev)
		})
	}
}

func TestResourceCreateDuplicate(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, texArgs(1, 67, 4, 4))
	first := tbl.items[1]
	wantErr(t, tbl.create(bufArgs(1, 8)), "resource 1: handle is already in use")
	if tbl.items[1] != first || first.kind != kindTexture || first.args.Width != 4 {
		t.Fatal("a refused duplicate replaced the record of handle 1")
	}
	if tbl.total != gpu3d.MinResourceBytes {
		t.Fatalf("total %d, want %d", tbl.total, gpu3d.MinResourceBytes)
	}
	wantCalls(t, dev, rgbaTexture(4, 4))
}

func TestResourceCreateDeviceFailure(t *testing.T) {
	tbl, dev := newTestTable(t)
	dev.fail["new-texture"] = true
	err := tbl.create(texArgs(1, 67, 4, 4))
	if !errors.Is(err, errFake) {
		t.Fatalf("create error %v does not wrap the device error", err)
	}
	wantErr(t, err, "resource 1: new texture")
	if len(tbl.items) != 0 || tbl.total != 0 {
		t.Fatalf("table holds %d records and total %d after a failed device call", len(tbl.items), tbl.total)
	}
	// A later create with the same handle works when the device works.
	delete(dev.fail, "new-texture")
	mustCreate(t, tbl, texArgs(1, 67, 4, 4))
	if tbl.total != gpu3d.MinResourceBytes {
		t.Fatalf("total %d, want %d", tbl.total, gpu3d.MinResourceBytes)
	}
	wantCalls(t, dev, rgbaTexture(4, 4), rgbaTexture(4, 4))
}

func TestResourceLimitBytes(t *testing.T) {
	tbl, dev := newTestTable(t)
	// Four depth records of 8192 x 8192 x 4 bytes make exactly 1 GiB. They make no GPU object.
	for h := uint32(1); h <= 4; h++ {
		mustCreate(t, tbl, depthArgs(h, 8192, 8192))
	}
	if tbl.total != 1<<30 {
		t.Fatalf("total %d, want %d", tbl.total, 1<<30)
	}

	// One more byte is refused. A texture that does not fit is refused before the device makes it.
	wantErr(t, tbl.create(bufArgs(5, 1)), "the limit is 1073741824")
	wantErr(t, tbl.create(texArgs(6, 67, 1, 1)), "the limit is 1073741824")
	if tbl.total != 1<<30 || len(tbl.items) != 4 {
		t.Fatalf("total %d and %d records after refusals, want %d and 4", tbl.total, len(tbl.items), 1<<30)
	}
	wantCalls(t, dev)

	// After unref of one record, a record of 256 MiB fits again.
	if err := tbl.unref(1); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, tbl, depthArgs(5, 8192, 8192))
	if tbl.total != 1<<30 {
		t.Fatalf("total %d, want %d", tbl.total, 1<<30)
	}
	wantCalls(t, dev)
}

// TestResourceLimitTiled fills the table with textures that take much more memory on a GPU than their texels.
// The device made each of them, so the table counts the memory of whole tiles and at least 64 KiB for each one.
func TestResourceLimitTiled(t *testing.T) {
	for _, c := range []struct {
		name string
		args func(handle uint32) vtest.ResourceArgs
		each int64 // bytes that one texture counts
	}{
		{"1 x 1 R8", func(h uint32) vtest.ResourceArgs { return texArgs(h, proto.FormatR8Unorm, 1, 1) }, 64 << 10},
		{"1 x 8192 R8", func(h uint32) vtest.ResourceArgs { return texArgs(h, proto.FormatR8Unorm, 1, 8192) }, 128 * 8192},
		{"1 x 8192 RGBA8", func(h uint32) vtest.ResourceArgs { return texArgs(h, proto.FormatR8G8B8A8Unorm, 1, 8192) }, 128 * 8192 * 4},
		{"8192 x 1 RGBA8", func(h uint32) vtest.ResourceArgs { return texArgs(h, proto.FormatR8G8B8A8Unorm, 8192, 1) }, 128 * 8192 * 4},
		{"129 x 129 RGBA8", func(h uint32) vtest.ResourceArgs { return texArgs(h, proto.FormatR8G8B8A8Unorm, 129, 129) }, 256 * 256 * 4},
		{"1 x 8192 depth", func(h uint32) vtest.ResourceArgs { return depthTexArgs(h, 1, 8192, proto.BindDepthStencil) }, 128 * 8192 * 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			tbl, _ := newTestTable(t)
			want := int(maxTotalBytes / c.each)
			var err error
			for err == nil && len(tbl.items) <= want {
				err = tbl.create(c.args(uint32(len(tbl.items) + 1)))
			}
			if err == nil || len(tbl.items) != want {
				t.Fatalf("the table holds %d textures and total %d, want the limit after %d", len(tbl.items), tbl.total, want)
			}
			wantErr(t, err, "the limit is 1073741824")
			if err := tbl.unref(1); err != nil {
				t.Fatal(err)
			}
			mustCreate(t, tbl, c.args(uint32(want+1)))
			for h := uint32(2); h <= uint32(want+1); h++ {
				if err := tbl.unref(h); err != nil {
					t.Fatal(err)
				}
			}
			if tbl.total != 0 {
				t.Fatalf("total %d after the last unref, want 0", tbl.total)
			}
		})
	}
}

func TestResourceLimitCount(t *testing.T) {
	tbl, dev := newTestTable(t)
	// Depth records of 1 x 1 x 4 bytes make no GPU object.
	for h := uint32(1); h <= 65536; h++ {
		mustCreate(t, tbl, depthArgs(h, 1, 1))
	}
	if len(tbl.items) != 65536 || tbl.total != 4*65536 {
		t.Fatalf("%d records and total %d, want 65536 and %d", len(tbl.items), tbl.total, 4*65536)
	}
	wantErr(t, tbl.create(depthArgs(65537, 1, 1)), "the limit is 65536")
	if len(tbl.items) != 65536 || tbl.total != 4*65536 {
		t.Fatalf("%d records and total %d after a refusal", len(tbl.items), tbl.total)
	}

	// After unref of one record, the next record fits.
	if err := tbl.unref(1); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, tbl, depthArgs(65537, 1, 1))
	wantCalls(t, dev)
}

func TestResourceBufferTransfer(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, bufArgs(2, 8))

	// Put inside the buffer, and at the end of the buffer.
	mustPut(t, tbl, bufBox(2, 2, 3), []byte{1, 2, 3})
	mustPut(t, tbl, bufBox(2, 5, 3), []byte{7, 8, 9})
	// A box of zero bytes at the end is nothing to do.
	mustPut(t, tbl, bufBox(2, 8, 0), nil)

	if got := mustGet(t, tbl, bufBox(2, 2, 3)); !slices.Equal(got, []byte{1, 2, 3}) {
		t.Fatalf("get inside: %v", got)
	}
	if got := mustGet(t, tbl, bufBox(2, 5, 3)); !slices.Equal(got, []byte{7, 8, 9}) {
		t.Fatalf("get at the end: %v", got)
	}
	if got := mustGet(t, tbl, bufBox(2, 8, 0)); len(got) != 0 {
		t.Fatalf("get of zero bytes: %v", got)
	}

	// get returns a copy: a change of the result does not change the buffer.
	got := mustGet(t, tbl, bufBox(2, 2, 3))
	got[0] = 99
	if again := mustGet(t, tbl, bufBox(2, 2, 3)); !slices.Equal(again, []byte{1, 2, 3}) {
		t.Fatalf("buffer changed to %v after a change of a copy", again)
	}

	bad := []struct {
		name string
		x    vtest.Transfer
		want string
	}{
		{"x past the end by one", bufBox(2, 6, 3), "above 8 bytes"},
		{"x overflow with width 2", vtest.Transfer{Handle: 2, X: 0xffffffff, W: 2, H: 1, D: 1, Size: 2}, "above 8 bytes"},
		{"height 2", vtest.Transfer{Handle: 2, W: 3, H: 2, D: 1, Size: 3}, "want 0 0 1 1"},
		{"depth 0", vtest.Transfer{Handle: 2, W: 3, H: 1, Size: 3}, "want 0 0 1 1"},
		{"y 1", vtest.Transfer{Handle: 2, Y: 1, W: 3, H: 1, D: 1, Size: 3}, "want 0 0 1 1"},
		{"level 1", vtest.Transfer{Handle: 2, Level: 1, W: 3, H: 1, D: 1, Size: 3}, "level 1, want 0"},
		{"size 4 for width 3", vtest.Transfer{Handle: 2, W: 3, H: 1, D: 1, Size: 4}, "buffer size 4, want width 3"},
		{"size 2 for width 3", vtest.Transfer{Handle: 2, W: 3, H: 1, D: 1, Size: 2}, "buffer size 2, want width 3"},
		{"size 1 for width 0", vtest.Transfer{Handle: 2, X: 8, H: 1, D: 1, Size: 1}, "buffer size 1, want width 0"},
		{"unknown handle", vtest.Transfer{Handle: 9, W: 1, H: 1, D: 1, Size: 1}, "unknown handle"},
	}
	for _, c := range bad {
		t.Run("put "+c.name, func(t *testing.T) {
			wantErr(t, tbl.put(c.x, make([]byte, c.x.Size)), c.want)
		})
		t.Run("get "+c.name, func(t *testing.T) {
			_, err := tbl.get(c.x)
			wantErr(t, err, c.want)
		})
	}

	// The data length must equal the transfer size.
	wantErr(t, tbl.put(bufBox(2, 0, 3), []byte{1, 2}), "put has 2 bytes")

	// No refused transfer changed the bytes.
	if got := mustGet(t, tbl, bufBox(2, 0, 8)); !slices.Equal(got, []byte{0, 0, 1, 2, 3, 7, 8, 9}) {
		t.Fatalf("buffer holds %v after refused transfers", got)
	}
	wantCalls(t, dev)
}

func TestResourceBufferGPUUpdate(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, bufArgs(2, 8))
	mustPut(t, tbl, bufBox(2, 2, 3), []byte{1, 2, 3})
	mustPut(t, tbl, bufBox(2, 5, 3), []byte{7, 8, 9})
	wantCalls(t, dev) // no GPU object before the first use

	buf, err := tbl.gpuBuffer(2)
	if err != nil {
		t.Fatal(err)
	}
	// The upload carries the bytes that the earlier puts wrote.
	created := []string{vertexBuffer(8), "buffer1 update off=0 data=00 00 01 02 03 07 08 09"}
	wantCalls(t, dev, created...)

	again, err := tbl.gpuBuffer(2)
	if err != nil {
		t.Fatal(err)
	}
	if again != buf {
		t.Fatal("gpuBuffer made a second buffer for handle 2")
	}
	wantCalls(t, dev, created...)

	// A put after the first use updates the GPU buffer at the offset of the box.
	mustPut(t, tbl, bufBox(2, 2, 3), []byte{4, 5, 6})
	wantCalls(t, dev, append(slices.Clone(created), "buffer1 update off=2 data=04 05 06")...)

	// A failed GPU update leaves the bytes of the record unchanged.
	dev.fail["buffer-update"] = true
	err = tbl.put(bufBox(2, 0, 1), []byte{0xaa})
	if !errors.Is(err, errFake) {
		t.Fatalf("put error %v does not wrap the device error", err)
	}
	wantErr(t, err, "update buffer")
	if got := mustGet(t, tbl, bufBox(2, 0, 8)); !slices.Equal(got, []byte{0, 0, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("buffer holds %v after a failed update", got)
	}
}

func TestResourceGPUBufferErrors(t *testing.T) {
	t.Run("upload fails", func(t *testing.T) {
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, bufArgs(2, 8))
		dev.fail["buffer-update"] = true
		_, err := tbl.gpuBuffer(2)
		if !errors.Is(err, errFake) {
			t.Fatalf("gpuBuffer error %v does not wrap the device error", err)
		}
		wantErr(t, err, "resource 2: upload buffer")
		if tbl.items[2].buf != nil {
			t.Fatal("a buffer that failed its upload is kept")
		}
		failed := []string{
			vertexBuffer(8),
			"buffer1 update off=0 data=00 00 00 00 00 00 00 00",
			"buffer1 close",
		}
		wantCalls(t, dev, failed...)

		// The next call creates a new buffer, because the failed one is not kept.
		delete(dev.fail, "buffer-update")
		if _, err := tbl.gpuBuffer(2); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, dev, append(failed,
			vertexBuffer(8),
			"buffer2 update off=0 data=00 00 00 00 00 00 00 00",
		)...)
	})

	t.Run("creation fails", func(t *testing.T) {
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, bufArgs(2, 8))
		dev.fail["new-buffer"] = true
		_, err := tbl.gpuBuffer(2)
		if !errors.Is(err, errFake) {
			t.Fatalf("gpuBuffer error %v does not wrap the device error", err)
		}
		wantErr(t, err, "resource 2: new buffer")
		if tbl.items[2].buf != nil {
			t.Fatal("a buffer is kept after a failed creation")
		}
		wantCalls(t, dev, vertexBuffer(8))
	})

	t.Run("texture handle", func(t *testing.T) {
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, texArgs(1, 67, 4, 4))
		_, err := tbl.gpuBuffer(1)
		wantErr(t, err, "resource 1: not a buffer")
		wantCalls(t, dev, rgbaTexture(4, 4))
	})

	t.Run("unknown handle", func(t *testing.T) {
		tbl, _ := newTestTable(t)
		_, err := tbl.gpuBuffer(9)
		wantErr(t, err, "unknown handle")
	})
}

func TestResourceColorTexture(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8X8Unorm, 4, 4))
	mustCreate(t, tbl, bufArgs(2, 8))
	mustCreate(t, tbl, depthArgs(3, 2, 2))

	tex, rec, err := tbl.colorTexture(1)
	if err != nil {
		t.Fatal(err)
	}
	if tex == nil || rec != tbl.items[1] || rec.tex != tex {
		t.Fatal("colorTexture does not return the texture of the record")
	}
	wantCalls(t, dev, fmt.Sprintf("new-texture %+v", gpu3d.TextureDesc{
		Width: 4, Height: 4, Format: gpu3d.FormatRGBX8,
		Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled,
	}))

	_, _, err = tbl.colorTexture(2)
	wantErr(t, err, "resource 2: not a color texture")
	_, _, err = tbl.colorTexture(3)
	wantErr(t, err, "resource 3: depth record has no GPU object")
	_, _, err = tbl.colorTexture(9)
	wantErr(t, err, "unknown handle")
}

func TestResourceTextureTransfer(t *testing.T) {
	// Each case uses a new table with texture 1, 8 x 4, format 67, and bind 10.
	newTex := func(t *testing.T) (*resourceTable, *fakeDevice) {
		t.Helper()
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 4))
		return tbl, dev
	}
	valid := []struct {
		name   string
		x      vtest.Transfer
		rect   image.Rectangle
		stride int // row length that reaches the device
	}{
		{"stride 0, 2 x 2 box", vtest.Transfer{Handle: 1, X: 1, Y: 1, W: 2, H: 2, D: 1, Size: 16}, image.Rect(1, 1, 3, 3), 8},
		{"stride 256, height 1", vtest.Transfer{Handle: 1, X: 2, Y: 3, W: 1, H: 1, D: 1, Stride: 256, Size: 4}, image.Rect(2, 3, 3, 4), 4},
		{"stride 256, height 2", vtest.Transfer{Handle: 1, W: 2, H: 2, D: 1, Stride: 256, Size: 512}, image.Rect(0, 0, 2, 2), 256},
		{"stride 32, height 2", vtest.Transfer{Handle: 1, X: 4, Y: 2, W: 2, H: 2, D: 1, Stride: 32, Size: 64}, image.Rect(4, 2, 6, 4), 32},
		{"whole texture", vtest.Transfer{Handle: 1, W: 8, H: 4, D: 1, Size: 128}, image.Rect(0, 0, 8, 4), 32},
	}
	for _, c := range valid {
		t.Run("put "+c.name, func(t *testing.T) {
			tbl, dev := newTex(t)
			mustPut(t, tbl, c.x, make([]byte, c.x.Size))
			wantCalls(t, dev, rgbaTexture(8, 4),
				fmt.Sprintf("texture1 update rect=%v stride=%d len=%d", c.rect, c.stride, c.x.Size))
		})
		t.Run("get "+c.name, func(t *testing.T) {
			tbl, dev := newTex(t)
			if got := mustGet(t, tbl, c.x); len(got) != int(c.x.Size) {
				t.Fatalf("get returned %d bytes, want %d", len(got), c.x.Size)
			}
			wantCalls(t, dev, rgbaTexture(8, 4),
				fmt.Sprintf("texture1 read rect=%v stride=%d", c.rect, c.stride))
		})
	}

	bad := []struct {
		name string
		x    vtest.Transfer
		want string
	}{
		{"stride 4 below the row length", vtest.Transfer{Handle: 1, W: 2, H: 2, D: 1, Stride: 4, Size: 8}, "stride 4 is below the row length 8"},
		{"size 15 for 16", vtest.Transfer{Handle: 1, W: 2, H: 2, D: 1, Size: 15}, "texture size 15, want 16"},
		{"size 17 for 16", vtest.Transfer{Handle: 1, W: 2, H: 2, D: 1, Size: 17}, "texture size 17, want 16"},
		{"size 0 for 16", vtest.Transfer{Handle: 1, W: 2, H: 2, D: 1}, "texture size 0, want 16"},
		{"x past the end", vtest.Transfer{Handle: 1, X: 7, W: 2, H: 1, D: 1, Size: 8}, "is above 8"},
		{"y past the end", vtest.Transfer{Handle: 1, Y: 3, W: 1, H: 2, D: 1, Size: 8}, "is above 4"},
		{"width 0", vtest.Transfer{Handle: 1, H: 1, D: 1}, "want at least 1"},
		{"height 0", vtest.Transfer{Handle: 1, W: 1, D: 1}, "want at least 1"},
		{"x overflow", vtest.Transfer{Handle: 1, X: 0xffffffff, W: 2, H: 1, D: 1, Size: 8}, "is above 8"},
		{"y overflow", vtest.Transfer{Handle: 1, Y: 0xffffffff, W: 1, H: 2, D: 1, Size: 8}, "is above 4"},
		{"width overflow", vtest.Transfer{Handle: 1, W: 0xffffffff, H: 1, D: 1, Size: 4}, "is above 8"},
		{"height overflow", vtest.Transfer{Handle: 1, W: 1, H: 0xffffffff, D: 1, Size: 4}, "is above 4"},
		{"z 1", vtest.Transfer{Handle: 1, Z: 1, W: 1, H: 1, D: 1, Size: 4}, "z 1 d 1, want 0 1"},
		{"d 2", vtest.Transfer{Handle: 1, W: 1, H: 1, D: 2, Size: 4}, "d 2, want 0 1"},
		{"d 0", vtest.Transfer{Handle: 1, W: 1, H: 1, Size: 4}, "d 0, want 0 1"},
		{"level 1", vtest.Transfer{Handle: 1, Level: 1, W: 1, H: 1, D: 1, Size: 4}, "level 1, want 0"},
		{"unknown handle", vtest.Transfer{Handle: 9, W: 1, H: 1, D: 1, Size: 4}, "unknown handle"},
	}
	for _, c := range bad {
		t.Run("put "+c.name, func(t *testing.T) {
			tbl, dev := newTex(t)
			wantErr(t, tbl.put(c.x, make([]byte, c.x.Size)), c.want)
			wantCalls(t, dev, rgbaTexture(8, 4))
		})
		t.Run("get "+c.name, func(t *testing.T) {
			tbl, dev := newTex(t)
			_, err := tbl.get(c.x)
			wantErr(t, err, c.want)
			wantCalls(t, dev, rgbaTexture(8, 4))
		})
	}

	tbl, dev := newTex(t)
	wantErr(t, tbl.put(valid[0].x, make([]byte, 15)), "put has 15 bytes")
	wantCalls(t, dev, rgbaTexture(8, 4))
}

// TestResourceTextureTexelSizes moves the rows of R8 and R16G16B16A16_FLOAT textures. A row of
// the transfer holds the width times the bytes of one texel.
func TestResourceTextureTexelSizes(t *testing.T) {
	cases := []struct {
		format uint32
		desc   gpu3d.Format
		texel  uint32
	}{
		{proto.FormatR8Unorm, gpu3d.FormatR8, 1},
		{proto.FormatR16G16B16A16Float, gpu3d.FormatRGBA16F, 8},
	}
	for _, c := range cases {
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, texArgs(1, c.format, 8, 4))
		create := fmt.Sprintf("new-texture %+v", gpu3d.TextureDesc{
			Width: 8, Height: 4, Format: c.desc, Usage: gpu3d.UsageRenderTarget | gpu3d.UsageSampled,
		})
		row := 3 * c.texel
		x := vtest.Transfer{Handle: 1, X: 1, Y: 1, W: 3, H: 2, D: 1, Size: 2 * row}
		mustPut(t, tbl, x, make([]byte, x.Size))
		if got := mustGet(t, tbl, x); len(got) != int(x.Size) {
			t.Fatalf("format %d: get returned %d bytes, want %d", c.format, len(got), x.Size)
		}
		rect := image.Rect(1, 1, 4, 3)
		wantCalls(t, dev, create,
			fmt.Sprintf("texture1 update rect=%v stride=%d len=%d", rect, row, x.Size),
			fmt.Sprintf("texture1 read rect=%v stride=%d", rect, row))
		x.Size = 2 * 3 * 4 // the size of four bytes for each texel
		wantErr(t, tbl.put(x, make([]byte, x.Size)), fmt.Sprintf("texture size 24, want %d", 2*row))
		x.Stride, x.Size = row-1, 2*(row-1)
		wantErr(t, tbl.put(x, make([]byte, x.Size)), fmt.Sprintf("stride %d is below the row length %d", row-1, row))
	}
}

func TestResourceTextureReadLength(t *testing.T) {
	x := vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Stride: 256, Size: 4}
	for _, n := range []int{3, 5} {
		tbl, dev := newTestTable(t)
		mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 4))
		dev.readOut = make([]byte, n)
		_, err := tbl.get(x)
		wantErr(t, err, fmt.Sprintf("device returned %d bytes, want 4", n))
	}

	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8A8Unorm, 8, 4))
	dev.fail["texture-read"] = true
	_, err := tbl.get(x)
	if !errors.Is(err, errFake) {
		t.Fatalf("get error %v does not wrap the device error", err)
	}

	dev.fail["texture-read"] = false
	dev.readOut = []byte{51, 102, 153, 255}
	if got := mustGet(t, tbl, x); !slices.Equal(got, dev.readOut) {
		t.Fatalf("get returned %v, want %v", got, dev.readOut)
	}
}

func TestResourceDepth(t *testing.T) {
	tbl, dev := newTestTable(t)
	// Depth formats 18, 19, and 21 make records without a GPU object. Format 20 makes a depth texture.
	for i, f := range []uint32{proto.FormatZ32Float, proto.FormatZ24UnormS8Uint, proto.FormatZ24X8Unorm} {
		a := depthArgs(uint32(i+1), 2, 2)
		a.Format = f
		mustCreate(t, tbl, a)
	}
	if len(tbl.items) != 3 || tbl.total != 3*16 {
		t.Fatalf("%d records and total %d, want 3 and 48", len(tbl.items), tbl.total)
	}
	wantCalls(t, dev)

	wantErr(t, tbl.put(vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Size: 4}, make([]byte, 4)), "resource 1: depth record has no data to transfer")
	_, err := tbl.get(vtest.Transfer{Handle: 1, W: 1, H: 1, D: 1, Size: 4})
	wantErr(t, err, "resource 1: depth record has no data to transfer")
	_, _, err = tbl.colorTexture(1)
	wantErr(t, err, "resource 1: depth record has no GPU object")
	_, err = tbl.gpuBuffer(1)
	wantErr(t, err, "resource 1: depth record has no GPU object")

	if err := tbl.unref(1); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 2*16 {
		t.Fatalf("total %d after unref, want 32", tbl.total)
	}
	wantCalls(t, dev)
}

func TestResourceUnrefClose(t *testing.T) {
	tbl, dev := newTestTable(t)
	mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4)) // 64 KiB, the smallest count of a texture
	mustCreate(t, tbl, bufArgs(2, 8))                               // 8 bytes
	mustCreate(t, tbl, depthArgs(3, 2, 2))                          // 16 bytes
	mustCreate(t, tbl, bufArgs(4, 4))                               // 4 bytes, no GPU object
	if _, err := tbl.gpuBuffer(2); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 64<<10+28 {
		t.Fatalf("total %d, want %d", tbl.total, 64<<10+28)
	}

	if err := tbl.unref(1); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 28 {
		t.Fatalf("total %d after unref of handle 1, want 28", tbl.total)
	}
	if err := tbl.unref(2); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 20 {
		t.Fatalf("total %d after unref of handle 2, want 20", tbl.total)
	}
	if err := tbl.unref(3); err != nil {
		t.Fatal(err)
	}
	if tbl.total != 4 {
		t.Fatalf("total %d after unref of handle 3, want 4", tbl.total)
	}
	wantErr(t, tbl.unref(9), "resource 9: unknown handle")
	wantErr(t, tbl.unref(1), "resource 1: unknown handle")

	// Handle 1 is free again.
	mustCreate(t, tbl, texArgs(1, proto.FormatR8G8B8A8Unorm, 4, 4))
	if tbl.total != 64<<10+4 {
		t.Fatalf("total %d after create, want %d", tbl.total, 64<<10+4)
	}
	calls := []string{
		rgbaTexture(4, 4),
		vertexBuffer(8),
		"buffer1 update off=0 data=00 00 00 00 00 00 00 00",
		"texture1 close",
		"buffer1 close",
		rgbaTexture(4, 4),
	}
	wantCalls(t, dev, calls...)

	// Close releases the one GPU object that is left. Buffer 4 has none.
	tbl.close()
	if len(tbl.items) != 0 || tbl.total != 0 {
		t.Fatalf("%d records and total %d after close, want 0 and 0", len(tbl.items), tbl.total)
	}
	closed := append(slices.Clone(calls), "texture2 close")
	wantCalls(t, dev, closed...)

	// A second close does nothing.
	tbl.close()
	wantCalls(t, dev, closed...)
}

func TestResourceFormats(t *testing.T) {
	colors := map[uint32]gpu3d.Format{
		proto.FormatB8G8R8A8Unorm: gpu3d.FormatBGRA8,
		proto.FormatB8G8R8X8Unorm: gpu3d.FormatBGRX8,
		proto.FormatR8G8B8A8Unorm: gpu3d.FormatRGBA8,
		proto.FormatR8G8B8X8Unorm: gpu3d.FormatRGBX8,
	}
	// The unsigned scaled format gives integers, and the vertex shader converts them to floats.
	vertices := map[uint32]vertexInput{
		proto.FormatR32Float:          {gpu3d.FormatR32F, tgsi.InputFloat},
		proto.FormatR32G32Float:       {gpu3d.FormatRG32F, tgsi.InputFloat},
		proto.FormatR32G32B32Float:    {gpu3d.FormatRGB32F, tgsi.InputFloat},
		proto.FormatR32G32B32A32Float: {gpu3d.FormatRGBA32F, tgsi.InputFloat},
		proto.FormatR8G8B8A8Unorm:     {gpu3d.FormatRGBA8Vertex, tgsi.InputFloat},
		proto.FormatR16G16Uscaled:     {gpu3d.FormatRG16Uint, tgsi.InputUint},
	}
	sampled := maps.Clone(colors)
	sampled[proto.FormatR8Unorm] = gpu3d.FormatR8
	sampled[proto.FormatR16G16B16A16Float] = gpu3d.FormatRGBA16F
	for f := uint32(0); f <= 300; f++ {
		want, ok := colors[f]
		if got, gotOK := colorFormat(f); got != want || gotOK != ok {
			t.Errorf("colorFormat(%d) = %v, %t; want %v, %t", f, got, gotOK, want, ok)
		}
		want, ok = sampled[f]
		if got, gotOK := textureFormat(f); got != want || gotOK != ok {
			t.Errorf("textureFormat(%d) = %v, %t; want %v, %t", f, got, gotOK, want, ok)
		}
		wantIn, inOK := vertices[f]
		if got, gotOK := vertexFormat(f); got != wantIn || gotOK != inOK {
			t.Errorf("vertexFormat(%d) = %v, %t; want %v, %t", f, got, gotOK, wantIn, inOK)
		}
	}
	if _, ok := colorFormat(0xffffffff); ok {
		t.Error("colorFormat accepts 0xffffffff")
	}
	if _, ok := textureFormat(0xffffffff); ok {
		t.Error("textureFormat accepts 0xffffffff")
	}
	if _, ok := vertexFormat(0xffffffff); ok {
		t.Error("vertexFormat accepts 0xffffffff")
	}
}
