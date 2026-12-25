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

package proto

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// row pairs a number of a header with the Go constant of the same name.
type row struct {
	num  uint64 // number in the header, typed by hand from the header
	name string // name without the C prefix
	got  uint64 // Go constant
}

var commandRows = []row{
	{0, "NOP", CmdNop},
	{1, "CREATE_OBJECT", CmdCreateObject},
	{2, "BIND_OBJECT", CmdBindObject},
	{3, "DESTROY_OBJECT", CmdDestroyObject},
	{4, "SET_VIEWPORT_STATE", CmdSetViewportState},
	{5, "SET_FRAMEBUFFER_STATE", CmdSetFramebufferState},
	{6, "SET_VERTEX_BUFFERS", CmdSetVertexBuffers},
	{7, "CLEAR", CmdClear},
	{8, "DRAW_VBO", CmdDrawVBO},
	{9, "RESOURCE_INLINE_WRITE", CmdResourceInlineWrite},
	{10, "SET_SAMPLER_VIEWS", CmdSetSamplerViews},
	{11, "SET_INDEX_BUFFER", CmdSetIndexBuffer},
	{12, "SET_CONSTANT_BUFFER", CmdSetConstantBuffer},
	{13, "SET_STENCIL_REF", CmdSetStencilRef},
	{14, "SET_BLEND_COLOR", CmdSetBlendColor},
	{15, "SET_SCISSOR_STATE", CmdSetScissorState},
	{16, "BLIT", CmdBlit},
	{17, "RESOURCE_COPY_REGION", CmdResourceCopyRegion},
	{18, "BIND_SAMPLER_STATES", CmdBindSamplerStates},
	{19, "BEGIN_QUERY", CmdBeginQuery},
	{20, "END_QUERY", CmdEndQuery},
	{21, "GET_QUERY_RESULT", CmdGetQueryResult},
	{22, "SET_POLYGON_STIPPLE", CmdSetPolygonStipple},
	{23, "SET_CLIP_STATE", CmdSetClipState},
	{24, "SET_SAMPLE_MASK", CmdSetSampleMask},
	{25, "SET_STREAMOUT_TARGETS", CmdSetStreamoutTargets},
	{26, "SET_RENDER_CONDITION", CmdSetRenderCondition},
	{27, "SET_UNIFORM_BUFFER", CmdSetUniformBuffer},
	{28, "SET_SUB_CTX", CmdSetSubCtx},
	{29, "CREATE_SUB_CTX", CmdCreateSubCtx},
	{30, "DESTROY_SUB_CTX", CmdDestroySubCtx},
	{31, "BIND_SHADER", CmdBindShader},
	{32, "SET_TESS_STATE", CmdSetTessState},
	{33, "SET_MIN_SAMPLES", CmdSetMinSamples},
	{34, "SET_SHADER_BUFFERS", CmdSetShaderBuffers},
	{35, "SET_SHADER_IMAGES", CmdSetShaderImages},
	{36, "MEMORY_BARRIER", CmdMemoryBarrier},
	{37, "LAUNCH_GRID", CmdLaunchGrid},
	{38, "SET_FRAMEBUFFER_STATE_NO_ATTACH", CmdSetFramebufferStateNoAttach},
	{39, "TEXTURE_BARRIER", CmdTextureBarrier},
	{40, "SET_ATOMIC_BUFFERS", CmdSetAtomicBuffers},
	{41, "SET_DEBUG_FLAGS", CmdSetDebugFlags},
	{42, "GET_QUERY_RESULT_QBO", CmdGetQueryResultQBO},
	{43, "TRANSFER3D", CmdTransfer3D},
	{44, "END_TRANSFERS", CmdEndTransfers},
	{45, "COPY_TRANSFER3D", CmdCopyTransfer3D},
	{46, "SET_TWEAKS", CmdSetTweaks},
	{47, "CLEAR_TEXTURE", CmdClearTexture},
	{48, "PIPE_RESOURCE_CREATE", CmdPipeResourceCreate},
	{49, "PIPE_RESOURCE_SET_TYPE", CmdPipeResourceSetType},
	{50, "GET_MEMORY_INFO", CmdGetMemoryInfo},
	{51, "EMIT_STRING_MARKER", CmdEmitStringMarker},
	{52, "LINK_SHADER", CmdLinkShader},
	{53, "CREATE_VIDEO_CODEC", CmdCreateVideoCodec},
	{54, "DESTROY_VIDEO_CODEC", CmdDestroyVideoCodec},
	{55, "CREATE_VIDEO_BUFFER", CmdCreateVideoBuffer},
	{56, "DESTROY_VIDEO_BUFFER", CmdDestroyVideoBuffer},
	{57, "BEGIN_FRAME", CmdBeginFrame},
	{58, "DECODE_MACROBLOCK", CmdDecodeMacroblock},
	{59, "DECODE_BITSTREAM", CmdDecodeBitstream},
	{60, "ENCODE_BITSTREAM", CmdEncodeBitstream},
	{61, "END_FRAME", CmdEndFrame},
	{62, "CLEAR_SURFACE", CmdClearSurface},
}

var objectRows = []row{
	{0, "NULL", ObjectNull},
	{1, "BLEND", ObjectBlend},
	{2, "RASTERIZER", ObjectRasterizer},
	{3, "DSA", ObjectDSA},
	{4, "SHADER", ObjectShader},
	{5, "VERTEX_ELEMENTS", ObjectVertexElements},
	{6, "SAMPLER_VIEW", ObjectSamplerView},
	{7, "SAMPLER_STATE", ObjectSamplerState},
	{8, "SURFACE", ObjectSurface},
	{9, "QUERY", ObjectQuery},
	{10, "STREAMOUT_TARGET", ObjectStreamoutTarget},
	{11, "MSAA_SURFACE", ObjectMSAASurface},
}

var stageRows = []row{
	{0, "VERTEX", StageVertex},
	{1, "FRAGMENT", StageFragment},
	{2, "GEOMETRY", StageGeometry},
	{3, "TESS_CTRL", StageTessControl},
	{4, "TESS_EVAL", StageTessEval},
	{5, "COMPUTE", StageCompute},
}

var formatRows = []row{
	{1, "B8G8R8A8_UNORM", FormatB8G8R8A8Unorm},
	{2, "B8G8R8X8_UNORM", FormatB8G8R8X8Unorm},
	{16, "Z16_UNORM", FormatZ16Unorm},
	{17, "Z32_UNORM", FormatZ32Unorm},
	{18, "Z32_FLOAT", FormatZ32Float},
	{19, "Z24_UNORM_S8_UINT", FormatZ24UnormS8Uint},
	{20, "S8_UINT_Z24_UNORM", FormatS8UintZ24Unorm},
	{21, "Z24X8_UNORM", FormatZ24X8Unorm},
	{28, "R32_FLOAT", FormatR32Float},
	{29, "R32G32_FLOAT", FormatR32G32Float},
	{30, "R32G32B32_FLOAT", FormatR32G32B32Float},
	{31, "R32G32B32A32_FLOAT", FormatR32G32B32A32Float},
	{53, "R16G16_USCALED", FormatR16G16Uscaled},
	{64, "R8_UNORM", FormatR8Unorm},
	{67, "R8G8B8A8_UNORM", FormatR8G8B8A8Unorm},
	{94, "R16G16B16A16_FLOAT", FormatR16G16B16A16Float},
	{134, "R8G8B8X8_UNORM", FormatR8G8B8X8Unorm},
}

// bindRows holds every VIRGL_BIND_ macro of virgl_hw.h. The numbers are the
// values of the macro expressions, such as (1u << 3).
var bindRows = []row{
	{0x1, "DEPTH_STENCIL", BindDepthStencil},
	{0x2, "RENDER_TARGET", BindRenderTarget},
	{0x8, "SAMPLER_VIEW", BindSamplerView},
	{0x10, "VERTEX_BUFFER", BindVertexBuffer},
	{0x20, "INDEX_BUFFER", BindIndexBuffer},
	{0x40, "CONSTANT_BUFFER", BindConstantBuffer},
	{0x80, "DISPLAY_TARGET", BindDisplayTarget},
	{0x100, "COMMAND_ARGS", BindCommandArgs},
	{0x800, "STREAM_OUTPUT", BindStreamOutput},
	{0x4000, "SHADER_BUFFER", BindShaderBuffer},
	{0x8000, "QUERY_BUFFER", BindQueryBuffer},
	{0x10000, "CURSOR", BindCursor},
	{0x20000, "CUSTOM", BindCustom},
	{0x40000, "SCANOUT", BindScanout},
	{0x80000, "STAGING", BindStaging},
	{0x100000, "SHARED", BindShared},
	{0x200000, "PREFER_EMULATED_BGRA", BindPreferEmulatedBGRA},
	{0x400000, "LINEAR", BindLinear},
	{0xff000000, "SHARED_SUBFLAGS", BindSharedSubflags},
	{0x1000000, "MINIGBM_CAMERA_WRITE", BindMinigbmCameraWrite},
	{0x2000000, "MINIGBM_CAMERA_READ", BindMinigbmCameraRead},
	{0x4000000, "MINIGBM_HW_VIDEO_DECODER", BindMinigbmHWVideoDecoder},
	{0x8000000, "MINIGBM_HW_VIDEO_ENCODER", BindMinigbmHWVideoEncoder},
	{0x10000000, "MINIGBM_SW_READ_OFTEN", BindMinigbmSWReadOften},
	{0x20000000, "MINIGBM_SW_READ_RARELY", BindMinigbmSWReadRarely},
	{0x40000000, "MINIGBM_SW_WRITE_OFTEN", BindMinigbmSWWriteOften},
	{0x80000000, "MINIGBM_SW_WRITE_RARELY", BindMinigbmSWWriteRarely},
	{0xf0000000, "MINIGBM_PROTECTED", BindMinigbmProtected},
}

var msgRows = []row{
	{1, "GET_CAPS", MsgGetCaps},
	{2, "RESOURCE_CREATE", MsgResourceCreate},
	{3, "RESOURCE_UNREF", MsgResourceUnref},
	{4, "TRANSFER_GET", MsgTransferGet},
	{5, "TRANSFER_PUT", MsgTransferPut},
	{6, "SUBMIT_CMD", MsgSubmitCmd},
	{7, "RESOURCE_BUSY_WAIT", MsgResourceBusyWait},
	{8, "CREATE_RENDERER", MsgCreateRenderer},
	{9, "GET_CAPS2", MsgGetCaps2},
	{10, "PING_PROTOCOL_VERSION", MsgPingProtocolVersion},
	{11, "PROTOCOL_VERSION", MsgProtocolVersion},
	{12, "RESOURCE_CREATE2", MsgResourceCreate2},
	{13, "TRANSFER_GET2", MsgTransferGet2},
	{14, "TRANSFER_PUT2", MsgTransferPut2},
	{15, "GET_PARAM", MsgGetParam},
	{16, "GET_CAPSET", MsgGetCapset},
	{17, "CONTEXT_INIT", MsgContextInit},
	{18, "RESOURCE_CREATE_BLOB", MsgResourceCreateBlob},
	{19, "SYNC_CREATE", MsgSyncCreate},
	{20, "SYNC_UNREF", MsgSyncUnref},
	{21, "SYNC_READ", MsgSyncRead},
	{22, "SYNC_WRITE", MsgSyncWrite},
	{23, "SYNC_WAIT", MsgSyncWait},
	{24, "SUBMIT_CMD2", MsgSubmitCmd2},
	{25, "DRM_SYNC_CREATE", MsgDrmSyncCreate},
	{26, "DRM_SYNC_DESTROY", MsgDrmSyncDestroy},
	{27, "DRM_SYNC_HANDLE_TO_FD", MsgDrmSyncHandleToFd},
	{28, "DRM_SYNC_FD_TO_HANDLE", MsgDrmSyncFdToHandle},
	{29, "DRM_SYNC_IMPORT_SYNC_FILE", MsgDrmSyncImportSyncFile},
	{30, "DRM_SYNC_EXPORT_SYNC_FILE", MsgDrmSyncExportSyncFile},
	{31, "DRM_SYNC_WAIT", MsgDrmSyncWait},
	{32, "DRM_SYNC_RESET", MsgDrmSyncReset},
	{33, "DRM_SYNC_SIGNAL", MsgDrmSyncSignal},
	{34, "DRM_SYNC_TIMELINE_SIGNAL", MsgDrmSyncTimelineSignal},
	{35, "DRM_SYNC_TIMELINE_WAIT", MsgDrmSyncTimelineWait},
	{36, "DRM_SYNC_QUERY", MsgDrmSyncQuery},
	{37, "DRM_SYNC_TRANSFER", MsgDrmSyncTransfer},
	{38, "RESOURCE_EXPORT_FD", MsgResourceExportFd},
}

var (
	reBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reLineComment  = regexp.MustCompile(`//[^\n]*`)
	reFormat       = regexp.MustCompile(`(VIRGL_FORMAT_\w+)\s*=\s*([0-9]+)\s*,`)
	reBind         = regexp.MustCompile(`(VIRGL_BIND_\w+)\s+\(\s*(0x[0-9a-fA-F]+|[0-9]+)u?\s*<<\s*([0-9]+)\s*\)`)
	reMsgID        = regexp.MustCompile(`(?m)^#define (VCMD_\w+)[ \t]+([0-9]+)[ \t]*$`)
)

// stripComments removes the block comments and the line comments of a C header.
func stripComments(s string) string {
	return reLineComment.ReplaceAllString(reBlockComment.ReplaceAllString(s, " "), "")
}

// readHeader reads a file of virgl/ref and removes its comments.
func readHeader(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "ref", name))
	if err != nil {
		t.Fatal(err)
	}
	return stripComments(strings.ReplaceAll(string(data), "\r\n", "\n")) // Git can write CRLF on Windows
}

// parseNumber converts a C number, such as 0x10 or 64.
func parseNumber(t *testing.T, s string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		t.Fatalf("parse number %q: %v", s, err)
	}
	return v
}

type enumEntry struct {
	name  string
	value uint64
}

// parseEnum reads the entries of a C enum. An entry without a value takes the
// value of the entry before it plus one.
func parseEnum(t *testing.T, text, enum string) []enumEntry {
	t.Helper()
	head := "enum " + enum + " {"
	start := strings.Index(text, head)
	if start < 0 {
		t.Fatalf("enum %s is not in the header", enum)
	}
	body := text[start+len(head):]
	end := strings.Index(body, "};")
	if end < 0 {
		t.Fatalf("enum %s has no closing brace", enum)
	}
	var entries []enumEntry
	var next uint64
	for _, field := range strings.Split(body[:end], ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		name, value := field, next
		if i := strings.IndexByte(field, '='); i >= 0 {
			name = strings.TrimSpace(field[:i])
			value = parseNumber(t, strings.TrimSpace(field[i+1:]))
		}
		entries = append(entries, enumEntry{name, value})
		next = value + 1
	}
	return entries
}

func enumMap(entries []enumEntry) map[string]uint64 {
	m := make(map[string]uint64, len(entries))
	for _, e := range entries {
		m[e.name] = e.value
	}
	return m
}

// compareRows compares each row with the header. The header map uses full names,
// so prefix joins the prefix and the name of a row.
func compareRows(t *testing.T, header map[string]uint64, prefix string, rows []row) {
	t.Helper()
	for _, r := range rows {
		want, ok := header[prefix+r.name]
		switch {
		case !ok:
			t.Errorf("%s%s is not in the header", prefix, r.name)
		case r.num != want:
			t.Errorf("%s%s: table has %d, header has %d", prefix, r.name, r.num, want)
		}
		if r.got != r.num {
			t.Errorf("Go constant of %s is %d, want %d", r.name, r.got, r.num)
		}
	}
}

func TestNames(t *testing.T) {
	t.Run("commands", func(t *testing.T) {
		enum := parseEnum(t, readHeader(t, "virgl_protocol.h"), "virgl_context_cmd")
		last := enum[len(enum)-1]
		if last.name != "VIRGL_MAX_COMMANDS" || last.value != uint64(len(commandRows)) {
			t.Errorf("header ends with %s = %d, table has %d commands", last.name, last.value, len(commandRows))
		}
		if n := len(enum) - 1; n != len(commandRows) {
			t.Errorf("header has %d commands, table has %d", n, len(commandRows))
		}
		compareRows(t, enumMap(enum), "VIRGL_CCMD_", commandRows)
		for _, r := range commandRows {
			if got := CmdName(uint8(r.num)); got != r.name {
				t.Errorf("CmdName(%d) = %q, want %q", r.num, got, r.name)
			}
		}
	})

	t.Run("objects", func(t *testing.T) {
		enum := parseEnum(t, readHeader(t, "virgl_protocol.h"), "virgl_object_type")
		last := enum[len(enum)-1]
		if last.name != "VIRGL_MAX_OBJECTS" || last.value != uint64(len(objectRows)) {
			t.Errorf("header ends with %s = %d, table has %d objects", last.name, last.value, len(objectRows))
		}
		compareRows(t, enumMap(enum), "VIRGL_OBJECT_", objectRows)
		for _, r := range objectRows {
			if got := ObjectName(uint8(r.num)); got != r.name {
				t.Errorf("ObjectName(%d) = %q, want %q", r.num, got, r.name)
			}
		}
	})

	t.Run("stages", func(t *testing.T) {
		enum := parseEnum(t, readHeader(t, "virgl_protocol.h"), "virgl_shader_stage")
		if len(enum) != len(stageRows) {
			t.Errorf("header has %d stages, table has %d", len(enum), len(stageRows))
		}
		compareRows(t, enumMap(enum), "VIRGL_SHADER_", stageRows)
	})

	t.Run("formats", func(t *testing.T) {
		values := make(map[string]uint64)
		for _, m := range reFormat.FindAllStringSubmatch(readHeader(t, "virgl_hw.h"), -1) {
			values[m[1]] = parseNumber(t, m[2])
		}
		compareRows(t, values, "VIRGL_FORMAT_", formatRows)
	})

	t.Run("bind", func(t *testing.T) {
		values := make(map[string]uint64)
		for _, m := range reBind.FindAllStringSubmatch(readHeader(t, "virgl_hw.h"), -1) {
			values[m[1]] = parseNumber(t, m[2]) << parseNumber(t, m[3])
		}
		if len(values) != len(bindRows) {
			t.Errorf("header defines %d bind flags, table has %d", len(values), len(bindRows))
		}
		compareRows(t, values, "VIRGL_BIND_", bindRows)
	})

	t.Run("ids", func(t *testing.T) {
		values := make(map[string]uint64)
		for _, m := range reMsgID.FindAllStringSubmatch(readHeader(t, "vtest_protocol.h"), -1) {
			values[m[1]] = parseNumber(t, m[2])
		}
		compareRows(t, values, "VCMD_", msgRows)
	})

	t.Run("unknown", func(t *testing.T) {
		if got := CmdName(63); got != "command 63" {
			t.Errorf("CmdName(63) = %q, want %q", got, "command 63")
		}
		if got := CmdName(200); got != "command 200" {
			t.Errorf("CmdName(200) = %q, want %q", got, "command 200")
		}
		if got := ObjectName(12); got != "object 12" {
			t.Errorf("ObjectName(12) = %q, want %q", got, "object 12")
		}
	})
}

// equalWords reports whether a and b hold the same words.
func equalWords(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// wantNext compares the four results of Next with literal values.
func wantNext(t *testing.T, words []uint32, cmd, obj uint8, args, rest []uint32) {
	t.Helper()
	gotCmd, gotObj, gotArgs, gotRest, err := Next(words)
	if err != nil {
		t.Fatalf("Next(%#x): %v", words, err)
	}
	if gotCmd != cmd || gotObj != obj {
		t.Errorf("Next(%#x) gave command %d object %d, want %d and %d", words, gotCmd, gotObj, cmd, obj)
	}
	if !equalWords(gotArgs, args) {
		t.Errorf("Next(%#x) gave args %#x, want %#x", words, gotArgs, args)
	}
	if !equalWords(gotRest, rest) {
		t.Errorf("Next(%#x) gave rest %#x, want %#x", words, gotRest, rest)
	}
}

func TestNext(t *testing.T) {
	t.Run("no payload", func(t *testing.T) {
		// CLEAR on object 0 with length 0.
		wantNext(t, []uint32{0x00000007}, 7, 0, nil, nil)
	})
	t.Run("one payload word", func(t *testing.T) {
		wantNext(t, []uint32{0x00010007, 0x2a}, 7, 0, []uint32{0x2a}, nil)
	})
	t.Run("three payload words", func(t *testing.T) {
		wantNext(t, []uint32{0x00030007, 1, 2, 3}, 7, 0, []uint32{1, 2, 3}, nil)
	})
	t.Run("three payload words and rest", func(t *testing.T) {
		wantNext(t, []uint32{0x00030007, 1, 2, 3, 9, 8}, 7, 0, []uint32{1, 2, 3}, []uint32{9, 8})
	})
	t.Run("object byte", func(t *testing.T) {
		// CREATE_OBJECT of a SURFACE (8) with length 2.
		wantNext(t, []uint32{0x00020801, 0xaa, 0xbb}, 1, 8, []uint32{0xaa, 0xbb}, nil)
	})
	t.Run("length above rest", func(t *testing.T) {
		_, _, _, _, err := Next([]uint32{0x00050004, 1, 2})
		const want = "proto: SET_VIEWPORT_STATE declares 5 words, 2 remain"
		if err == nil || err.Error() != want {
			t.Errorf("Next error = %v, want %q", err, want)
		}
	})
	t.Run("unknown command in error", func(t *testing.T) {
		_, _, _, _, err := Next([]uint32{0x00030063, 1})
		const want = "proto: command 99 declares 3 words, 1 remain"
		if err == nil || err.Error() != want {
			t.Errorf("Next error = %v, want %q", err, want)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if _, _, _, _, err := Next(nil); err == nil {
			t.Error("Next(nil) gave no error")
		}
		if _, _, _, _, err := Next([]uint32{}); err == nil {
			t.Error("Next of an empty slice gave no error")
		}
	})
	t.Run("largest length", func(t *testing.T) {
		words := make([]uint32, 65536)
		words[0] = 0xffff0007 // CLEAR with length 65535
		for i := 1; i < len(words); i++ {
			words[i] = uint32(i)
		}
		cmd, obj, args, rest, err := Next(words)
		if err != nil {
			t.Fatal(err)
		}
		if cmd != 7 || obj != 0 || len(args) != 65535 || len(rest) != 0 {
			t.Fatalf("command %d object %d, %d args, %d rest", cmd, obj, len(args), len(rest))
		}
		if args[0] != 1 || args[len(args)-1] != 65535 {
			t.Errorf("args start with %d and end with %d", args[0], args[len(args)-1])
		}
	})
	t.Run("largest length one word short", func(t *testing.T) {
		words := make([]uint32, 65535)
		words[0] = 0xffff0007
		_, _, _, _, err := Next(words)
		const want = "proto: CLEAR declares 65535 words, 65534 remain"
		if err == nil || err.Error() != want {
			t.Errorf("Next error = %v, want %q", err, want)
		}
	})
	t.Run("append to args keeps rest", func(t *testing.T) {
		words := []uint32{0x00020007, 1, 2, 99}
		_, _, args, rest, err := Next(words)
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, 42)
		if !equalWords(rest, []uint32{99}) {
			t.Errorf("rest is %#x after an append to args, want [0x63]", rest)
		}
		if !equalWords(args, []uint32{1, 2, 42}) {
			t.Errorf("args is %#x, want [0x1 0x2 0x2a]", args)
		}
	})
}

func TestWords(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		got, err := Words(nil)
		if err != nil || len(got) != 0 {
			t.Errorf("Words(nil) = %#x, %v, want no words and no error", got, err)
		}
	})
	t.Run("little endian", func(t *testing.T) {
		got, err := Words([]byte{0x01, 0, 0, 0, 0xef, 0xbe, 0xad, 0xde})
		if err != nil {
			t.Fatal(err)
		}
		if !equalWords(got, []uint32{1, 0xdeadbeef}) {
			t.Errorf("Words gave %#x, want [0x1 0xdeadbeef]", got)
		}
	})
	t.Run("length not a multiple of 4", func(t *testing.T) {
		for _, n := range []int{1, 2, 3, 5, 7} {
			_, err := Words(make([]byte, n))
			if err == nil || !strings.HasPrefix(err.Error(), "proto: ") {
				t.Errorf("Words of %d bytes gave error %v, want an error with prefix proto:", n, err)
			}
		}
	})
}

// writeFile writes data to a file in a temporary directory and returns its path.
func writeFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rec.stream")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// wantReadError verifies that ReadStream fails with an error that has the prefix and the substring.
func wantReadError(t *testing.T, data []byte, substr string) {
	t.Helper()
	_, err := ReadStream(writeFile(t, data))
	if err == nil {
		t.Fatalf("ReadStream gave no error, want one with %q", substr)
	}
	if !strings.HasPrefix(err.Error(), "proto: ") {
		t.Errorf("error %q has no prefix proto:", err)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Errorf("error %q does not contain %q", err, substr)
	}
}

func TestReadStream(t *testing.T) {
	t.Run("empty file", func(t *testing.T) {
		msgs, err := ReadStream(writeFile(t, nil))
		if err != nil {
			t.Fatal(err)
		}
		if msgs == nil || len(msgs) != 0 {
			t.Errorf("got %d messages, want an empty slice", len(msgs))
		}
	})
	t.Run("one record", func(t *testing.T) {
		msgs, err := ReadStream(writeFile(t, []byte{0, 4, 0, 0, 0, 'a', 'b', 'c', 'd'}))
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].Server || string(msgs[0].Data) != "abcd" {
			t.Errorf("got %+v, want one client message abcd", msgs)
		}
	})
	t.Run("two records", func(t *testing.T) {
		data := []byte{0, 3, 0, 0, 0, 'x', 'y', 'z', 1, 0, 0, 0, 0}
		msgs, err := ReadStream(writeFile(t, data))
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 2 {
			t.Fatalf("got %d messages, want 2", len(msgs))
		}
		if msgs[0].Server || string(msgs[0].Data) != "xyz" {
			t.Errorf("first message is %+v, want client xyz", msgs[0])
		}
		if !msgs[1].Server || len(msgs[1].Data) != 0 {
			t.Errorf("second message is %+v, want an empty server reply", msgs[1])
		}
	})
	t.Run("little endian length", func(t *testing.T) {
		// Length 0x0102 is 258 bytes.
		data := append([]byte{0, 0x02, 0x01, 0, 0}, bytes.Repeat([]byte{0x55}, 258)...)
		msgs, err := ReadStream(writeFile(t, data))
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || len(msgs[0].Data) != 258 {
			t.Errorf("got %d messages, want one message of 258 bytes", len(msgs))
		}
	})
	t.Run("direction 2", func(t *testing.T) {
		wantReadError(t, []byte{2, 0, 0, 0, 0}, "direction 2")
	})
	t.Run("length 64 MiB plus 1", func(t *testing.T) {
		// Length 0x04000001 is 64 MiB plus 1 byte. The file holds no body.
		wantReadError(t, []byte{0, 0x01, 0x00, 0x00, 0x04}, "64 MiB")
	})
	t.Run("length 64 MiB is accepted", func(t *testing.T) {
		// Length 0x04000000 is exactly 64 MiB. The error is the cut body, not the limit.
		_, err := ReadStream(writeFile(t, []byte{0, 0x00, 0x00, 0x00, 0x04}))
		if err == nil || strings.Contains(err.Error(), "64 MiB") {
			t.Errorf("error %v, want a cut body without the limit text", err)
		}
	})
	t.Run("cut header", func(t *testing.T) {
		// The second record starts at offset 6 and holds 2 of its 5 header bytes.
		wantReadError(t, []byte{0, 1, 0, 0, 0, 'a', 1, 2}, "offset 6")
	})
	t.Run("cut body", func(t *testing.T) {
		wantReadError(t, []byte{0, 10, 0, 0, 0, 'a', 'b'}, "offset 0")
	})
}

// formatCounts prints command counts in order of the command number.
func formatCounts(counts map[uint8]int) string {
	cmds := make([]int, 0, len(counts))
	for c := range counts {
		cmds = append(cmds, int(c))
	}
	sort.Ints(cmds)
	parts := make([]string, 0, len(cmds))
	for _, c := range cmds {
		parts = append(parts, fmt.Sprintf("%s(%d)=%d", CmdName(uint8(c)), c, counts[uint8(c)]))
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// clientLengthError compares the length word of a client message with its body.
func clientLengthError(data []byte) error {
	if len(data) < 8 {
		return fmt.Errorf("client message holds %d bytes, want at least 8", len(data))
	}
	length := uint64(binary.LittleEndian.Uint32(data[0:4]))
	id := binary.LittleEndian.Uint32(data[4:8])
	body := uint64(len(data) - 8)
	switch id {
	case 8: // CREATE_RENDERER: the length counts bytes.
		if length != body {
			return fmt.Errorf("CREATE_RENDERER length %d, body %d bytes", length, body)
		}
	case 5: // TRANSFER_PUT: 11 words, then Size bytes without padding.
		if len(data) < 52 {
			return fmt.Errorf("TRANSFER_PUT holds %d bytes, want at least 52", len(data))
		}
		size := uint64(binary.LittleEndian.Uint32(data[48:52]))
		if want := 11 + (size+3)/4; length != want {
			return fmt.Errorf("TRANSFER_PUT length %d, want %d for %d data bytes", length, want, size)
		}
		if want := 44 + size; body != want {
			return fmt.Errorf("TRANSFER_PUT body %d bytes, want %d", body, want)
		}
	default: // Other requests: the length counts words.
		if length*4 != body {
			return fmt.Errorf("message %d length %d words, body %d bytes", id, length, body)
		}
	}
	return nil
}

func TestRecordings(t *testing.T) {
	// The counts come from the table "Commands in each stream" of virgl/testdata/README.md.
	tests := []struct {
		file string
		want map[uint8]int
	}{
		{"clear.stream", map[uint8]int{1: 3, 5: 1, 7: 1, 28: 1, 29: 1, 38: 1}},
		{"triangle.stream", map[uint8]int{
			1: 7, 2: 4, 4: 1, 5: 1, 6: 1, 7: 1, 8: 1, 14: 1, 22: 1,
			28: 1, 29: 1, 31: 2, 32: 1, 33: 1, 38: 1, 52: 1,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			msgs, err := ReadStream(filepath.Join("..", "testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			counts := make(map[uint8]int)
			for i, m := range msgs {
				if m.Server {
					continue
				}
				if err := clientLengthError(m.Data); err != nil {
					t.Fatalf("record %d: %v", i, err)
				}
				if binary.LittleEndian.Uint32(m.Data[4:8]) != 6 { // ID 6: SUBMIT_CMD
					continue
				}
				words, err := Words(m.Data[8:])
				if err != nil {
					t.Fatalf("record %d: %v", i, err)
				}
				for rest := words; len(rest) > 0; {
					cmd, _, _, next, err := Next(rest)
					if err != nil {
						t.Fatalf("record %d: %v", i, err)
					}
					counts[cmd]++
					rest = next
				}
			}
			if !reflect.DeepEqual(counts, tc.want) {
				t.Errorf("found commands %s, want %s", formatCounts(counts), formatCounts(tc.want))
			}
		})
	}
}

func FuzzNext(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x07, 0x00, 0x02, 0x00, 0x2a, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		words, err := Words(data[:len(data)&^3])
		if err != nil {
			t.Fatalf("Words of a multiple of 4 gave %v", err)
		}
		for len(words) > 0 {
			_, _, args, rest, err := Next(words)
			if err != nil {
				return
			}
			if len(args)+len(rest)+1 != len(words) {
				t.Fatalf("args %d and rest %d do not split %d words", len(args), len(rest), len(words))
			}
			words = rest
		}
	})
}

func FuzzWords(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 0, 0})
	f.Add([]byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, data []byte) {
		words, err := Words(data)
		if err != nil {
			if len(data)%4 == 0 {
				t.Fatalf("Words of %d bytes gave %v", len(data), err)
			}
			return
		}
		if len(words)*4 != len(data) {
			t.Fatalf("Words gave %d words for %d bytes", len(words), len(data))
		}
	})
}
