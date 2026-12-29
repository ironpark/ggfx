//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"bytes"
	"encoding/binary"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/ironpark/ggfx/internal/graphics"
)

var updateGolden = flag.Bool("update", false, "regenerate the zig/tests/golden/batch_*.bin files")

func TestABILayout(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Fatalf("expected 64-bit pointer size, got %d", unsafe.Sizeof(uintptr(0)))
	}
	if DriverABIVersion != 3 {
		t.Fatalf("DriverABIVersion = %d, want 3", DriverABIVersion)
	}
	if OpClearDepth != 10 || OpSetQuads != 11 || OpDrawQuads != 12 {
		t.Fatalf("unexpected quad/depth opcodes: clearDepth=%d setQuads=%d drawQuads=%d", OpClearDepth, OpSetQuads, OpDrawQuads)
	}
	if CapFlagSupports3D != (1<<8) || CapFlagInstancedQuads != (1<<9) {
		t.Fatalf("unexpected cap flags: 3d=%#x instancedQuads=%#x", CapFlagSupports3D, CapFlagInstancedQuads)
	}
	if ShaderFlagIs3D != (1<<1) || ShaderFlagVertexReadsUser != (1<<2) {
		t.Fatalf("unexpected 3D shader flags: is3d=%#x vtxUser=%#x", ShaderFlagIs3D, ShaderFlagVertexReadsUser)
	}
	if ImageFlagDepth != (1<<0) || VerticesFlagSharedArena != (1<<0) {
		t.Fatalf("unexpected command flags: depth=%#x sharedVerts=%#x", ImageFlagDepth, VerticesFlagSharedArena)
	}
	if ExternalMaxFormats != 8 || ExternalImageFlagOpaque != (1<<0) {
		t.Fatalf("unexpected external image constants: maxFormats=%d opaqueFlag=%#x", ExternalMaxFormats, ExternalImageFlagOpaque)
	}
	if externalNV12FlagSupported != (1<<0) || drmFormatNV12 != 0x3231564e {
		t.Fatalf("unexpected NV12 constants: supportedFlag=%#x drmFormat=%#x", externalNV12FlagSupported, drmFormatNV12)
	}
	if yuvMatrixDefault != 0 || yuvMatrixBT601 != 1 || yuvMatrixBT709 != 2 || yuvMatrixBT2020 != 3 {
		t.Fatalf("unexpected YUV matrices: %d %d %d %d", yuvMatrixDefault, yuvMatrixBT601, yuvMatrixBT709, yuvMatrixBT2020)
	}
	if yuvRangeDefault != 0 || yuvRangeLimited != 1 || yuvRangeFull != 2 {
		t.Fatalf("unexpected YUV ranges: %d %d %d", yuvRangeDefault, yuvRangeLimited, yuvRangeFull)
	}

	type fieldCheck struct {
		name string
		got  uintptr
		want uintptr
	}

	checks := []fieldCheck{
		// Rect (16 B)
		{"sizeof(NativeLoop)", unsafe.Sizeof(NativeLoop{}), 120},
		{"NativeLoop.ID", unsafe.Offsetof(NativeLoop{}.ID), 0},
		{"NativeLoop.Bounds", unsafe.Offsetof(NativeLoop{}.Bounds), 8},
		{"NativeLoop.Clip", unsafe.Offsetof(NativeLoop{}.Clip), 24},
		{"NativeLoop.Scale", unsafe.Offsetof(NativeLoop{}.Scale), 40},
		{"NativeLoop.SpriteID", unsafe.Offsetof(NativeLoop{}.SpriteID), 48},
		{"NativeLoop.Sprite", unsafe.Offsetof(NativeLoop{}.Sprite), 56},
		{"NativeLoop.SpriteWidth", unsafe.Offsetof(NativeLoop{}.SpriteWidth), 64},
		{"NativeLoop.SpriteHeight", unsafe.Offsetof(NativeLoop{}.SpriteHeight), 68},
		{"NativeLoop.SpriteStride", unsafe.Offsetof(NativeLoop{}.SpriteStride), 72},
		{"NativeLoop.Color", unsafe.Offsetof(NativeLoop{}.Color), 76},
		{"NativeLoop.ClipRadius", unsafe.Offsetof(NativeLoop{}.ClipRadius), 80},
		{"NativeLoop.CornerRadius", unsafe.Offsetof(NativeLoop{}.CornerRadius), 84},
		{"NativeLoop.Kind", unsafe.Offsetof(NativeLoop{}.Kind), 88},
		{"NativeLoop.MinOpacity", unsafe.Offsetof(NativeLoop{}.MinOpacity), 92},
		{"NativeLoop.PeriodNs", unsafe.Offsetof(NativeLoop{}.PeriodNs), 96},
		{"NativeLoop.PhaseNs", unsafe.Offsetof(NativeLoop{}.PhaseNs), 104},
		{"NativeLoop.HopPx", unsafe.Offsetof(NativeLoop{}.HopPx), 112},

		{"sizeof(MotionEase)", unsafe.Sizeof(MotionEase{}), 20},
		{"MotionEase.Kind", unsafe.Offsetof(MotionEase{}.Kind), 0},
		{"MotionEase.X1", unsafe.Offsetof(MotionEase{}.X1), 4},
		{"MotionEase.Y2", unsafe.Offsetof(MotionEase{}.Y2), 16},

		{"sizeof(MotionTrack)", unsafe.Sizeof(MotionTrack{}), 56},
		{"MotionTrack.Values", unsafe.Offsetof(MotionTrack{}.Values), 0},
		{"MotionTrack.Times", unsafe.Offsetof(MotionTrack{}.Times), 8},
		{"MotionTrack.Eases", unsafe.Offsetof(MotionTrack{}.Eases), 16},
		{"MotionTrack.Count", unsafe.Offsetof(MotionTrack{}.Count), 24},
		{"MotionTrack.Property", unsafe.Offsetof(MotionTrack{}.Property), 28},
		{"MotionTrack.Flags", unsafe.Offsetof(MotionTrack{}.Flags), 29},
		{"MotionTrack.DurationNs", unsafe.Offsetof(MotionTrack{}.DurationNs), 32},
		{"MotionTrack.Repeat", unsafe.Offsetof(MotionTrack{}.Repeat), 40},
		{"MotionTrack.BeginNs", unsafe.Offsetof(MotionTrack{}.BeginNs), 48},

		{"sizeof(MotionFramePixels)", unsafe.Sizeof(MotionFramePixels{}), 16},
		{"MotionFramePixels.Pixels", unsafe.Offsetof(MotionFramePixels{}.Pixels), 0},
		{"MotionFramePixels.Stride", unsafe.Offsetof(MotionFramePixels{}.Stride), 8},

		{"sizeof(motionLayerWithFade)", unsafe.Sizeof(motionLayerWithFade{}), 144},
		{"motionLayerWithFade.ClipFade", unsafe.Offsetof(motionLayerWithFade{}.ClipFade), 128},
		{"sizeof(MotionLayer)", unsafe.Sizeof(MotionLayer{}), 128},
		{"MotionLayer.ID", unsafe.Offsetof(MotionLayer{}.ID), 0},
		{"MotionLayer.Parent", unsafe.Offsetof(MotionLayer{}.Parent), 8},
		{"MotionLayer.Frame", unsafe.Offsetof(MotionLayer{}.Frame), 16},
		{"MotionLayer.Clip", unsafe.Offsetof(MotionLayer{}.Clip), 32},
		{"MotionLayer.Scale", unsafe.Offsetof(MotionLayer{}.Scale), 48},
		{"MotionLayer.AnchorX", unsafe.Offsetof(MotionLayer{}.AnchorX), 56},
		{"MotionLayer.AnchorY", unsafe.Offsetof(MotionLayer{}.AnchorY), 60},
		{"MotionLayer.ClipRadius", unsafe.Offsetof(MotionLayer{}.ClipRadius), 64},
		{"MotionLayer.CornerRadius", unsafe.Offsetof(MotionLayer{}.CornerRadius), 68},
		{"MotionLayer.Color", unsafe.Offsetof(MotionLayer{}.Color), 72},
		{"MotionLayer.Content", unsafe.Offsetof(MotionLayer{}.Content), 76},
		{"MotionLayer.SpriteID", unsafe.Offsetof(MotionLayer{}.SpriteID), 80},
		{"MotionLayer.SpriteVersion", unsafe.Offsetof(MotionLayer{}.SpriteVersion), 88},
		{"MotionLayer.Sprite", unsafe.Offsetof(MotionLayer{}.Sprite), 96},
		{"MotionLayer.SpriteWidth", unsafe.Offsetof(MotionLayer{}.SpriteWidth), 104},
		{"MotionLayer.SpriteHeight", unsafe.Offsetof(MotionLayer{}.SpriteHeight), 108},
		{"MotionLayer.SpriteStride", unsafe.Offsetof(MotionLayer{}.SpriteStride), 112},
		{"MotionLayer.TrackCount", unsafe.Offsetof(MotionLayer{}.TrackCount), 116},
		{"MotionLayer.Tracks", unsafe.Offsetof(MotionLayer{}.Tracks), 120},
		{"sizeof(Rect)", unsafe.Sizeof(Rect{}), 16},
		{"Rect.X0", unsafe.Offsetof(Rect{}.X0), 0},
		{"Rect.Y0", unsafe.Offsetof(Rect{}.Y0), 4},
		{"Rect.X1", unsafe.Offsetof(Rect{}.X1), 8},
		{"Rect.Y1", unsafe.Offsetof(Rect{}.Y1), 12},

		// Blend (6 B)
		{"sizeof(Blend)", unsafe.Sizeof(Blend{}), 6},
		{"Blend.SrcRGB", unsafe.Offsetof(Blend{}.SrcRGB), 0},
		{"Blend.SrcA", unsafe.Offsetof(Blend{}.SrcA), 1},
		{"Blend.DstRGB", unsafe.Offsetof(Blend{}.DstRGB), 2},
		{"Blend.DstA", unsafe.Offsetof(Blend{}.DstA), 3},
		{"Blend.OpRGB", unsafe.Offsetof(Blend{}.OpRGB), 4},
		{"Blend.OpA", unsafe.Offsetof(Blend{}.OpA), 5},

		// RenderState (4 B)
		{"sizeof(RenderState)", unsafe.Sizeof(RenderState{}), 4},
		{"RenderState.DepthFunc", unsafe.Offsetof(RenderState{}.DepthFunc), 0},
		{"RenderState.DepthWrite", unsafe.Offsetof(RenderState{}.DepthWrite), 1},
		{"RenderState.CullMode", unsafe.Offsetof(RenderState{}.CullMode), 2},
		{"RenderState.Reserved", unsafe.Offsetof(RenderState{}.Reserved), 3},

		// DeviceOptions (48 B)
		{"sizeof(DeviceOptions)", unsafe.Sizeof(DeviceOptions{}), 48},
		{"DeviceOptions.StructSize", unsafe.Offsetof(DeviceOptions{}.StructSize), 0},
		{"DeviceOptions.ABIVersion", unsafe.Offsetof(DeviceOptions{}.ABIVersion), 4},
		{"DeviceOptions.Backend", unsafe.Offsetof(DeviceOptions{}.Backend), 8},
		{"DeviceOptions.ColorSpace", unsafe.Offsetof(DeviceOptions{}.ColorSpace), 12},
		{"DeviceOptions.Flags", unsafe.Offsetof(DeviceOptions{}.Flags), 16},
		{"DeviceOptions.FramesInFlight", unsafe.Offsetof(DeviceOptions{}.FramesInFlight), 20},
		{"DeviceOptions.DXFeatureLevel", unsafe.Offsetof(DeviceOptions{}.DXFeatureLevel), 24},
		{"DeviceOptions.MainThreadMode", unsafe.Offsetof(DeviceOptions{}.MainThreadMode), 28},
		{"DeviceOptions.Reserved", unsafe.Offsetof(DeviceOptions{}.Reserved), 32},

		// DriverCaps (112 B)
		{"sizeof(DriverCaps)", unsafe.Sizeof(DriverCaps{}), 112},
		{"DriverCaps.StructSize", unsafe.Offsetof(DriverCaps{}.StructSize), 0},
		{"DriverCaps.Backend", unsafe.Offsetof(DriverCaps{}.Backend), 4},
		{"DriverCaps.MaxImageSize", unsafe.Offsetof(DriverCaps{}.MaxImageSize), 8},
		{"DriverCaps.Flags", unsafe.Offsetof(DriverCaps{}.Flags), 12},
		{"DriverCaps.ShaderFormat", unsafe.Offsetof(DriverCaps{}.ShaderFormat), 16},
		{"DriverCaps.ShaderVersion", unsafe.Offsetof(DriverCaps{}.ShaderVersion), 20},
		{"DriverCaps.ColorSpace", unsafe.Offsetof(DriverCaps{}.ColorSpace), 24},
		{"DriverCaps.FramesInFlight", unsafe.Offsetof(DriverCaps{}.FramesInFlight), 28},
		{"DriverCaps.DeviceName", unsafe.Offsetof(DriverCaps{}.DeviceName), 32},
		{"DriverCaps.MaxUploadArenaBytes", unsafe.Offsetof(DriverCaps{}.MaxUploadArenaBytes), 96},
		{"DriverCaps.VertexAlignment", unsafe.Offsetof(DriverCaps{}.VertexAlignment), 104},
		{"DriverCaps.Reserved0", unsafe.Offsetof(DriverCaps{}.Reserved0), 108},

		// CmdHeader (8 B)
		{"sizeof(CmdHeader)", unsafe.Sizeof(CmdHeader{}), 8},
		{"CmdHeader.Op", unsafe.Offsetof(CmdHeader{}.Op), 0},
		{"CmdHeader.Flags", unsafe.Offsetof(CmdHeader{}.Flags), 1},
		{"CmdHeader.Aux", unsafe.Offsetof(CmdHeader{}.Aux), 2},
		{"CmdHeader.Size", unsafe.Offsetof(CmdHeader{}.Size), 4},

		// Batch (48 B)
		{"sizeof(Batch)", unsafe.Sizeof(Batch{}), 48},
		{"Batch.StructSize", unsafe.Offsetof(Batch{}.StructSize), 0},
		{"Batch.CmdCount", unsafe.Offsetof(Batch{}.CmdCount), 4},
		{"Batch.Cmds", unsafe.Offsetof(Batch{}.Cmds), 8},
		{"Batch.CmdsLen", unsafe.Offsetof(Batch{}.CmdsLen), 16},
		{"Batch.Payload", unsafe.Offsetof(Batch{}.Payload), 24},
		{"Batch.PayloadLen", unsafe.Offsetof(Batch{}.PayloadLen), 32},
		{"Batch.Sequence", unsafe.Offsetof(Batch{}.Sequence), 40},

		// SubmitResult (24 B)
		{"sizeof(SubmitResult)", unsafe.Sizeof(SubmitResult{}), 24},
		{"SubmitResult.Flags", unsafe.Offsetof(SubmitResult{}.Flags), 0},
		{"SubmitResult.PresentedSurfaces", unsafe.Offsetof(SubmitResult{}.PresentedSurfaces), 4},
		{"SubmitResult.CompletedFrames", unsafe.Offsetof(SubmitResult{}.CompletedFrames), 8},
		{"SubmitResult.Reserved", unsafe.Offsetof(SubmitResult{}.Reserved), 16},

		// ShaderStage (32 B)
		{"sizeof(ShaderStage)", unsafe.Sizeof(ShaderStage{}), 32},
		{"ShaderStage.Code", unsafe.Offsetof(ShaderStage{}.Code), 0},
		{"ShaderStage.CodeLen", unsafe.Offsetof(ShaderStage{}.CodeLen), 8},
		{"ShaderStage.Entry", unsafe.Offsetof(ShaderStage{}.Entry), 16},
		{"ShaderStage.EntryLen", unsafe.Offsetof(ShaderStage{}.EntryLen), 24},
		{"ShaderStage.Reserved", unsafe.Offsetof(ShaderStage{}.Reserved), 28},

		// ShaderDesc (88 B)
		{"sizeof(ShaderDesc)", unsafe.Sizeof(ShaderDesc{}), 88},
		{"ShaderDesc.StructSize", unsafe.Offsetof(ShaderDesc{}.StructSize), 0},
		{"ShaderDesc.Format", unsafe.Offsetof(ShaderDesc{}.Format), 4},
		{"ShaderDesc.TextureCount", unsafe.Offsetof(ShaderDesc{}.TextureCount), 8},
		{"ShaderDesc.UserUniformDwords", unsafe.Offsetof(ShaderDesc{}.UserUniformDwords), 12},
		{"ShaderDesc.Flags", unsafe.Offsetof(ShaderDesc{}.Flags), 16},
		{"ShaderDesc.Reserved", unsafe.Offsetof(ShaderDesc{}.Reserved), 20},
		{"ShaderDesc.Vertex", unsafe.Offsetof(ShaderDesc{}.Vertex), 24},
		{"ShaderDesc.Fragment", unsafe.Offsetof(ShaderDesc{}.Fragment), 56},

		// SurfaceDesc (40 B)
		{"sizeof(SurfaceDesc)", unsafe.Sizeof(SurfaceDesc{}), 40},
		{"SurfaceDesc.StructSize", unsafe.Offsetof(SurfaceDesc{}.StructSize), 0},
		{"SurfaceDesc.Kind", unsafe.Offsetof(SurfaceDesc{}.Kind), 4},
		{"SurfaceDesc.Flags", unsafe.Offsetof(SurfaceDesc{}.Flags), 8},
		{"SurfaceDesc.Reserved", unsafe.Offsetof(SurfaceDesc{}.Reserved), 12},
		{"SurfaceDesc.Handle1", unsafe.Offsetof(SurfaceDesc{}.Handle1), 16},
		{"SurfaceDesc.Handle2", unsafe.Offsetof(SurfaceDesc{}.Handle2), 24},
		{"SurfaceDesc.WidthHint", unsafe.Offsetof(SurfaceDesc{}.WidthHint), 32},
		{"SurfaceDesc.HeightHint", unsafe.Offsetof(SurfaceDesc{}.HeightHint), 36},

		// SurfaceCaps (16 B)
		{"sizeof(SurfaceCaps)", unsafe.Sizeof(SurfaceCaps{}), 16},
		{"SurfaceCaps.StructSize", unsafe.Offsetof(SurfaceCaps{}.StructSize), 0},
		{"SurfaceCaps.Flags", unsafe.Offsetof(SurfaceCaps{}.Flags), 4},
		{"SurfaceCaps.NativeFormat", unsafe.Offsetof(SurfaceCaps{}.NativeFormat), 8},
		{"SurfaceCaps.Reserved", unsafe.Offsetof(SurfaceCaps{}.Reserved), 12},

		// ReadRegion (32 B)
		{"sizeof(ReadRegion)", unsafe.Sizeof(ReadRegion{}), 32},
		{"ReadRegion.Rect", unsafe.Offsetof(ReadRegion{}.Rect), 0},
		{"ReadRegion.Dst", unsafe.Offsetof(ReadRegion{}.Dst), 16},
		{"ReadRegion.DstLen", unsafe.Offsetof(ReadRegion{}.DstLen), 24},

		// DebugStats (64 B)
		{"sizeof(DebugStats)", unsafe.Sizeof(DebugStats{}), 64},
		{"DebugStats.LiveImages", unsafe.Offsetof(DebugStats{}.LiveImages), 0},
		{"DebugStats.LiveShaders", unsafe.Offsetof(DebugStats{}.LiveShaders), 8},
		{"DebugStats.LiveSurfaces", unsafe.Offsetof(DebugStats{}.LiveSurfaces), 16},
		{"DebugStats.LivePipelines", unsafe.Offsetof(DebugStats{}.LivePipelines), 24},
		{"DebugStats.Submits", unsafe.Offsetof(DebugStats{}.Submits), 32},
		{"DebugStats.Draws", unsafe.Offsetof(DebugStats{}.Draws), 40},
		{"DebugStats.BindsSkipped", unsafe.Offsetof(DebugStats{}.BindsSkipped), 48},
		{"DebugStats.UploadedBytes", unsafe.Offsetof(DebugStats{}.UploadedBytes), 56},

		// UploadArena (40 B)
		{"sizeof(UploadArena)", unsafe.Sizeof(UploadArena{}), 40},
		{"UploadArena.StructSize", unsafe.Offsetof(UploadArena{}.StructSize), 0},
		{"UploadArena.ArenaID", unsafe.Offsetof(UploadArena{}.ArenaID), 4},
		{"UploadArena.Ptr", unsafe.Offsetof(UploadArena{}.Ptr), 8},
		{"UploadArena.Capacity", unsafe.Offsetof(UploadArena{}.Capacity), 16},
		{"UploadArena.Alignment", unsafe.Offsetof(UploadArena{}.Alignment), 24},
		{"UploadArena.Flags", unsafe.Offsetof(UploadArena{}.Flags), 28},
		{"UploadArena.RowPitchAlignment", unsafe.Offsetof(UploadArena{}.RowPitchAlignment), 32},
		{"UploadArena.Reserved", unsafe.Offsetof(UploadArena{}.Reserved), 36},

		// VerticesHost (24 B) & VerticesShared (24 B)
		{"sizeof(VerticesHost)", unsafe.Sizeof(VerticesHost{}), 24},
		{"VerticesHost.Vertices", unsafe.Offsetof(VerticesHost{}.Vertices), 0},
		{"VerticesHost.Indices", unsafe.Offsetof(VerticesHost{}.Indices), 8},
		{"VerticesHost.Reserved", unsafe.Offsetof(VerticesHost{}.Reserved), 16},

		{"sizeof(VerticesShared)", unsafe.Sizeof(VerticesShared{}), 24},
		{"VerticesShared.ArenaID", unsafe.Offsetof(VerticesShared{}.ArenaID), 0},
		{"VerticesShared.VOffset", unsafe.Offsetof(VerticesShared{}.VOffset), 4},
		{"VerticesShared.VBytes", unsafe.Offsetof(VerticesShared{}.VBytes), 8},
		{"VerticesShared.IOffset", unsafe.Offsetof(VerticesShared{}.IOffset), 12},
		{"VerticesShared.IBytes", unsafe.Offsetof(VerticesShared{}.IBytes), 16},
		{"VerticesShared.Reserved", unsafe.Offsetof(VerticesShared{}.Reserved), 20},

		// Phase 5 Vulkan DRM & DMA-BUF descriptors (ABI v4 extension)
		{"sizeof(DMABufPlane)", unsafe.Sizeof(DMABufPlane{}), 24},
		{"DMABufPlane.FD", unsafe.Offsetof(DMABufPlane{}.FD), 0},
		{"DMABufPlane.Stride", unsafe.Offsetof(DMABufPlane{}.Stride), 4},
		{"DMABufPlane.Offset", unsafe.Offsetof(DMABufPlane{}.Offset), 8},
		{"DMABufPlane.Reserved", unsafe.Offsetof(DMABufPlane{}.Reserved), 12},
		{"DMABufPlane.Modifier", unsafe.Offsetof(DMABufPlane{}.Modifier), 16},

		{"sizeof(DMABufDesc)", unsafe.Sizeof(DMABufDesc{}), 120},
		{"DMABufDesc.StructSize", unsafe.Offsetof(DMABufDesc{}.StructSize), 0},
		{"DMABufDesc.Width", unsafe.Offsetof(DMABufDesc{}.Width), 4},
		{"DMABufDesc.Height", unsafe.Offsetof(DMABufDesc{}.Height), 8},
		{"DMABufDesc.FourCC", unsafe.Offsetof(DMABufDesc{}.FourCC), 12},
		{"DMABufDesc.SyncFileFD", unsafe.Offsetof(DMABufDesc{}.SyncFileFD), 16},
		{"DMABufDesc.PlaneCount", unsafe.Offsetof(DMABufDesc{}.PlaneCount), 20},
		{"DMABufDesc.Planes", unsafe.Offsetof(DMABufDesc{}.Planes), 24},

		{"sizeof(VulkanDRMModifier)", unsafe.Sizeof(VulkanDRMModifier{}), 16},
		{"VulkanDRMModifier.FourCC", unsafe.Offsetof(VulkanDRMModifier{}.FourCC), 0},
		{"VulkanDRMModifier.Reserved", unsafe.Offsetof(VulkanDRMModifier{}.Reserved), 4},
		{"VulkanDRMModifier.Modifier", unsafe.Offsetof(VulkanDRMModifier{}.Modifier), 8},

		{"sizeof(VulkanDRMInfo)", unsafe.Sizeof(VulkanDRMInfo{}), 32},
		{"VulkanDRMInfo.StructSize", unsafe.Offsetof(VulkanDRMInfo{}.StructSize), 0},
		{"VulkanDRMInfo.Available", unsafe.Offsetof(VulkanDRMInfo{}.Available), 4},
		{"VulkanDRMInfo.HasRender", unsafe.Offsetof(VulkanDRMInfo{}.HasRender), 8},
		{"VulkanDRMInfo.ModifierCount", unsafe.Offsetof(VulkanDRMInfo{}.ModifierCount), 12},
		{"VulkanDRMInfo.RenderMajor", unsafe.Offsetof(VulkanDRMInfo{}.RenderMajor), 16},
		{"VulkanDRMInfo.RenderMinor", unsafe.Offsetof(VulkanDRMInfo{}.RenderMinor), 24},

		// macOS Metal IOSurface & Windows Direct3D 12 external image structs (Issue #8)
		{"sizeof(MetalExternalInfo)", unsafe.Sizeof(MetalExternalInfo{}), 56},
		{"alignof(MetalExternalInfo)", unsafe.Alignof(MetalExternalInfo{}), 4},
		{"MetalExternalInfo.StructSize", unsafe.Offsetof(MetalExternalInfo{}.StructSize), 0},
		{"MetalExternalInfo.Available", unsafe.Offsetof(MetalExternalInfo{}.Available), 4},
		{"MetalExternalInfo.SupportsOpaque", unsafe.Offsetof(MetalExternalInfo{}.SupportsOpaque), 8},
		{"MetalExternalInfo.SupportsSharedEvent", unsafe.Offsetof(MetalExternalInfo{}.SupportsSharedEvent), 12},
		{"MetalExternalInfo.FormatCount", unsafe.Offsetof(MetalExternalInfo{}.FormatCount), 16},
		{"MetalExternalInfo.Formats", unsafe.Offsetof(MetalExternalInfo{}.Formats), 20},
		{"MetalExternalInfo.NV12Flags", unsafe.Offsetof(MetalExternalInfo{}.NV12Flags), 52},

		{"sizeof(IOSurfaceDesc)", unsafe.Sizeof(IOSurfaceDesc{}), 32},
		{"alignof(IOSurfaceDesc)", unsafe.Alignof(IOSurfaceDesc{}), 8},
		{"IOSurfaceDesc.StructSize", unsafe.Offsetof(IOSurfaceDesc{}.StructSize), 0},
		{"IOSurfaceDesc.Flags", unsafe.Offsetof(IOSurfaceDesc{}.Flags), 4},
		{"IOSurfaceDesc.Surface", unsafe.Offsetof(IOSurfaceDesc{}.Surface), 8},
		{"IOSurfaceDesc.SharedEvent", unsafe.Offsetof(IOSurfaceDesc{}.SharedEvent), 16},
		{"IOSurfaceDesc.SharedEventValue", unsafe.Offsetof(IOSurfaceDesc{}.SharedEventValue), 24},

		{"sizeof(DX12ExternalInfo)", unsafe.Sizeof(DX12ExternalInfo{}), 64},
		{"alignof(DX12ExternalInfo)", unsafe.Alignof(DX12ExternalInfo{}), 4},
		{"DX12ExternalInfo.StructSize", unsafe.Offsetof(DX12ExternalInfo{}.StructSize), 0},
		{"DX12ExternalInfo.Available", unsafe.Offsetof(DX12ExternalInfo{}.Available), 4},
		{"DX12ExternalInfo.AdapterLUIDLow", unsafe.Offsetof(DX12ExternalInfo{}.AdapterLUIDLow), 8},
		{"DX12ExternalInfo.AdapterLUIDHigh", unsafe.Offsetof(DX12ExternalInfo{}.AdapterLUIDHigh), 12},
		{"DX12ExternalInfo.SupportsFence", unsafe.Offsetof(DX12ExternalInfo{}.SupportsFence), 16},
		{"DX12ExternalInfo.SupportsOpaqueSwizzle", unsafe.Offsetof(DX12ExternalInfo{}.SupportsOpaqueSwizzle), 20},
		{"DX12ExternalInfo.FormatCount", unsafe.Offsetof(DX12ExternalInfo{}.FormatCount), 24},
		{"DX12ExternalInfo.Formats", unsafe.Offsetof(DX12ExternalInfo{}.Formats), 28},
		{"DX12ExternalInfo.NV12Flags", unsafe.Offsetof(DX12ExternalInfo{}.NV12Flags), 60},

		{"sizeof(D3DTextureDesc)", unsafe.Sizeof(D3DTextureDesc{}), 32},
		{"alignof(D3DTextureDesc)", unsafe.Alignof(D3DTextureDesc{}), 8},
		{"D3DTextureDesc.StructSize", unsafe.Offsetof(D3DTextureDesc{}.StructSize), 0},
		{"D3DTextureDesc.Flags", unsafe.Offsetof(D3DTextureDesc{}.Flags), 4},
		{"D3DTextureDesc.Handle", unsafe.Offsetof(D3DTextureDesc{}.Handle), 8},
		{"D3DTextureDesc.Fence", unsafe.Offsetof(D3DTextureDesc{}.Fence), 16},
		{"D3DTextureDesc.FenceValue", unsafe.Offsetof(D3DTextureDesc{}.FenceValue), 24},

		// NV12 external image import result
		{"sizeof(ExternalNV12Out)", unsafe.Sizeof(ExternalNV12Out{}), 32},
		{"alignof(ExternalNV12Out)", unsafe.Alignof(ExternalNV12Out{}), 4},
		{"ExternalNV12Out.StructSize", unsafe.Offsetof(ExternalNV12Out{}.StructSize), 0},
		{"ExternalNV12Out.Width", unsafe.Offsetof(ExternalNV12Out{}.Width), 4},
		{"ExternalNV12Out.Height", unsafe.Offsetof(ExternalNV12Out{}.Height), 8},
		{"ExternalNV12Out.UVWidth", unsafe.Offsetof(ExternalNV12Out{}.UVWidth), 12},
		{"ExternalNV12Out.UVHeight", unsafe.Offsetof(ExternalNV12Out{}.UVHeight), 16},
		{"ExternalNV12Out.YUVMatrix", unsafe.Offsetof(ExternalNV12Out{}.YUVMatrix), 20},
		{"ExternalNV12Out.YUVRange", unsafe.Offsetof(ExternalNV12Out{}.YUVRange), 24},
		{"ExternalNV12Out.Reserved", unsafe.Offsetof(ExternalNV12Out{}.Reserved), 28},

		// Command records
		{"sizeof(CmdSetVertices)", unsafe.Sizeof(CmdSetVertices{}), 40},
		{"CmdSetVertices.Hdr", unsafe.Offsetof(CmdSetVertices{}.Hdr), 0},
		{"CmdSetVertices.VertexFloatCount", unsafe.Offsetof(CmdSetVertices{}.VertexFloatCount), 8},
		{"CmdSetVertices.IndexCount", unsafe.Offsetof(CmdSetVertices{}.IndexCount), 12},
		{"CmdSetVertices.Data", unsafe.Offsetof(CmdSetVertices{}.Data), 16},

		{"sizeof(QuadsHost)", unsafe.Sizeof(QuadsHost{}), 16},
		{"QuadsHost.Quads", unsafe.Offsetof(QuadsHost{}.Quads), 0},
		{"QuadsHost.Reserved", unsafe.Offsetof(QuadsHost{}.Reserved), 8},
		{"sizeof(QuadsShared)", unsafe.Sizeof(QuadsShared{}), 16},
		{"QuadsShared.ArenaID", unsafe.Offsetof(QuadsShared{}.ArenaID), 0},
		{"QuadsShared.Offset", unsafe.Offsetof(QuadsShared{}.Offset), 4},
		{"QuadsShared.Bytes", unsafe.Offsetof(QuadsShared{}.Bytes), 8},
		{"QuadsShared.Reserved", unsafe.Offsetof(QuadsShared{}.Reserved), 12},
		{"sizeof(CmdSetQuads)", unsafe.Sizeof(CmdSetQuads{}), 32},
		{"CmdSetQuads.Hdr", unsafe.Offsetof(CmdSetQuads{}.Hdr), 0},
		{"CmdSetQuads.QuadCount", unsafe.Offsetof(CmdSetQuads{}.QuadCount), 8},
		{"CmdSetQuads.Reserved", unsafe.Offsetof(CmdSetQuads{}.Reserved), 12},
		{"CmdSetQuads.Data", unsafe.Offsetof(CmdSetQuads{}.Data), 16},

		{"sizeof(CmdNewImage)", unsafe.Sizeof(CmdNewImage{}), 32},
		{"CmdNewImage.Hdr", unsafe.Offsetof(CmdNewImage{}.Hdr), 0},
		{"CmdNewImage.ID", unsafe.Offsetof(CmdNewImage{}.ID), 8},
		{"CmdNewImage.Width", unsafe.Offsetof(CmdNewImage{}.Width), 12},
		{"CmdNewImage.Height", unsafe.Offsetof(CmdNewImage{}.Height), 16},
		{"CmdNewImage.InternalWidth", unsafe.Offsetof(CmdNewImage{}.InternalWidth), 20},
		{"CmdNewImage.InternalHeight", unsafe.Offsetof(CmdNewImage{}.InternalHeight), 24},
		{"CmdNewImage.Reserved", unsafe.Offsetof(CmdNewImage{}.Reserved), 28},

		{"sizeof(CmdNewScreenImage)", unsafe.Sizeof(CmdNewScreenImage{}), 32},
		{"CmdNewScreenImage.Hdr", unsafe.Offsetof(CmdNewScreenImage{}.Hdr), 0},
		{"CmdNewScreenImage.SurfaceHandle", unsafe.Offsetof(CmdNewScreenImage{}.SurfaceHandle), 8},
		{"CmdNewScreenImage.ID", unsafe.Offsetof(CmdNewScreenImage{}.ID), 16},
		{"CmdNewScreenImage.Width", unsafe.Offsetof(CmdNewScreenImage{}.Width), 20},
		{"CmdNewScreenImage.Height", unsafe.Offsetof(CmdNewScreenImage{}.Height), 24},
		{"CmdNewScreenImage.Reserved", unsafe.Offsetof(CmdNewScreenImage{}.Reserved), 28},

		{"sizeof(CmdDisposeImage)", unsafe.Sizeof(CmdDisposeImage{}), 16},
		{"CmdDisposeImage.Hdr", unsafe.Offsetof(CmdDisposeImage{}.Hdr), 0},
		{"CmdDisposeImage.ID", unsafe.Offsetof(CmdDisposeImage{}.ID), 8},
		{"CmdDisposeImage.Reserved", unsafe.Offsetof(CmdDisposeImage{}.Reserved), 12},

		{"sizeof(CmdDisposeShader)", unsafe.Sizeof(CmdDisposeShader{}), 16},
		{"CmdDisposeShader.Hdr", unsafe.Offsetof(CmdDisposeShader{}.Hdr), 0},
		{"CmdDisposeShader.ID", unsafe.Offsetof(CmdDisposeShader{}.ID), 8},
		{"CmdDisposeShader.Reserved", unsafe.Offsetof(CmdDisposeShader{}.Reserved), 12},

		{"sizeof(CmdDisposeSurface)", unsafe.Sizeof(CmdDisposeSurface{}), 16},
		{"CmdDisposeSurface.Hdr", unsafe.Offsetof(CmdDisposeSurface{}.Hdr), 0},
		{"CmdDisposeSurface.SurfaceHandle", unsafe.Offsetof(CmdDisposeSurface{}.SurfaceHandle), 8},

		{"sizeof(PixelsRegion)", unsafe.Sizeof(PixelsRegion{}), 24},
		{"PixelsRegion.Rect", unsafe.Offsetof(PixelsRegion{}.Rect), 0},
		{"PixelsRegion.PayloadOffset", unsafe.Offsetof(PixelsRegion{}.PayloadOffset), 16},
		{"PixelsRegion.PayloadLen", unsafe.Offsetof(PixelsRegion{}.PayloadLen), 20},

		{"sizeof(CmdWritePixels)", unsafe.Sizeof(CmdWritePixels{}), 16},
		{"CmdWritePixels.Hdr", unsafe.Offsetof(CmdWritePixels{}.Hdr), 0},
		{"CmdWritePixels.ImageID", unsafe.Offsetof(CmdWritePixels{}.ImageID), 8},
		{"CmdWritePixels.Count", unsafe.Offsetof(CmdWritePixels{}.Count), 12},

		{"sizeof(DrawRegion)", unsafe.Sizeof(DrawRegion{}), 24},
		{"DrawRegion.Rect", unsafe.Offsetof(DrawRegion{}.Rect), 0},
		{"DrawRegion.IndexCount", unsafe.Offsetof(DrawRegion{}.IndexCount), 16},
		{"DrawRegion.Reserved", unsafe.Offsetof(DrawRegion{}.Reserved), 20},

		{"sizeof(CmdDrawTriangles)", unsafe.Sizeof(CmdDrawTriangles{}), 80},
		{"CmdDrawTriangles.Hdr", unsafe.Offsetof(CmdDrawTriangles{}.Hdr), 0},
		{"CmdDrawTriangles.DstID", unsafe.Offsetof(CmdDrawTriangles{}.DstID), 8},
		{"CmdDrawTriangles.ShaderID", unsafe.Offsetof(CmdDrawTriangles{}.ShaderID), 12},
		{"CmdDrawTriangles.SrcIDs", unsafe.Offsetof(CmdDrawTriangles{}.SrcIDs), 16},
		{"CmdDrawTriangles.IndexOffset", unsafe.Offsetof(CmdDrawTriangles{}.IndexOffset), 32},
		{"CmdDrawTriangles.RegionCount", unsafe.Offsetof(CmdDrawTriangles{}.RegionCount), 36},
		{"CmdDrawTriangles.Blend", unsafe.Offsetof(CmdDrawTriangles{}.Blend), 40},
		{"CmdDrawTriangles.Reserved0", unsafe.Offsetof(CmdDrawTriangles{}.Reserved0), 46},
		{"CmdDrawTriangles.InternalVersion", unsafe.Offsetof(CmdDrawTriangles{}.InternalVersion), 48},
		{"CmdDrawTriangles.UserVersion", unsafe.Offsetof(CmdDrawTriangles{}.UserVersion), 56},
		{"CmdDrawTriangles.InternalOffset", unsafe.Offsetof(CmdDrawTriangles{}.InternalOffset), 64},
		{"CmdDrawTriangles.UserOffset", unsafe.Offsetof(CmdDrawTriangles{}.UserOffset), 68},
		{"CmdDrawTriangles.UserDwords", unsafe.Offsetof(CmdDrawTriangles{}.UserDwords), 72},
		{"CmdDrawTriangles.RenderState", unsafe.Offsetof(CmdDrawTriangles{}.RenderState), 76},

		{"sizeof(CmdSetDamage)", unsafe.Sizeof(CmdSetDamage{}), 24},
		{"CmdSetDamage.Hdr", unsafe.Offsetof(CmdSetDamage{}.Hdr), 0},
		{"CmdSetDamage.SurfaceHandle", unsafe.Offsetof(CmdSetDamage{}.SurfaceHandle), 8},
		{"CmdSetDamage.Count", unsafe.Offsetof(CmdSetDamage{}.Count), 16},
		{"CmdSetDamage.Reserved", unsafe.Offsetof(CmdSetDamage{}.Reserved), 20},

		{"sizeof(CmdClearDepth)", unsafe.Sizeof(CmdClearDepth{}), 32},
		{"CmdClearDepth.Hdr", unsafe.Offsetof(CmdClearDepth{}.Hdr), 0},
		{"CmdClearDepth.ImageID", unsafe.Offsetof(CmdClearDepth{}.ImageID), 8},
		{"CmdClearDepth.Depth", unsafe.Offsetof(CmdClearDepth{}.Depth), 12},
		{"CmdClearDepth.Rect", unsafe.Offsetof(CmdClearDepth{}.Rect), 16},
	}

	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// The NV12 constants and the layout of the structs that carry them are those of ggfx_driver.h,
// which is read here where the source tree has it.
func TestABINV12MatchesHeader(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "zig", "include", "ggfx_driver.h"))
	if err != nil {
		t.Skipf("no ggfx_driver.h to compare with: %v", err)
	}
	header := string(src)

	defines := map[string]uint64{}
	for _, m := range regexp.MustCompile(`(?m)^#define\s+(GGFX_\w+)\s+(?:\(1u << (\d+)\)|(0x[0-9a-fA-F]+|\d+)u)\s`).FindAllStringSubmatch(header, -1) {
		if m[2] != "" {
			shift, _ := strconv.ParseUint(m[2], 10, 6)
			defines[m[1]] = 1 << shift
			continue
		}
		v, err := strconv.ParseUint(m[3], 0, 64)
		if err != nil {
			t.Fatalf("%s: %v", m[1], err)
		}
		defines[m[1]] = v
	}
	for _, c := range []struct {
		name string
		got  uint32
	}{
		{"GGFX_EXTERNAL_NV12_FLAG_SUPPORTED", externalNV12FlagSupported},
		{"GGFX_DRM_FORMAT_NV12", drmFormatNV12},
		{"GGFX_YUV_MATRIX_DEFAULT", yuvMatrixDefault},
		{"GGFX_YUV_MATRIX_BT601", yuvMatrixBT601},
		{"GGFX_YUV_MATRIX_BT709", yuvMatrixBT709},
		{"GGFX_YUV_MATRIX_BT2020", yuvMatrixBT2020},
		{"GGFX_YUV_RANGE_DEFAULT", yuvRangeDefault},
		{"GGFX_YUV_RANGE_LIMITED", yuvRangeLimited},
		{"GGFX_YUV_RANGE_FULL", yuvRangeFull},
		{"GGFX_EXTERNAL_MAX_FORMATS", ExternalMaxFormats},
		{"GGFX_EXTERNAL_IMAGE_FLAG_OPAQUE", ExternalImageFlagOpaque},
	} {
		want, ok := defines[c.name]
		if !ok {
			t.Errorf("ggfx_driver.h defines no %s", c.name)
		} else if uint64(c.got) != want {
			t.Errorf("%s = %#x here, and %#x in ggfx_driver.h", c.name, c.got, want)
		}
	}

	// The members of the three structs, in order: all are uint32_t or int32_t but the array
	// of formats, so the order is the layout.
	members := func(name string) []string {
		t.Helper()
		m := regexp.MustCompile(`(?s)typedef struct ` + name + ` \{(.*?)\} ` + name + `;`).FindStringSubmatch(header)
		if m == nil {
			t.Fatalf("ggfx_driver.h has no struct %s", name)
		}
		var res []string
		for _, f := range regexp.MustCompile(`(?m)^\s*(u?int32_t)\s+(\w+)(\[\w+\])?;`).FindAllStringSubmatch(m[1], -1) {
			res = append(res, f[2])
		}
		return res
	}
	for _, c := range []struct {
		name string
		want []string
	}{
		{"GgfxExternalNV12Out", []string{"struct_size", "width", "height", "uv_width", "uv_height", "yuv_matrix", "yuv_range", "reserved"}},
		{"GgfxMetalExternalInfo", []string{"struct_size", "available", "supports_opaque", "supports_shared_event", "format_count", "formats", "nv12_flags"}},
		{"GgfxDX12ExternalInfo", []string{"struct_size", "available", "adapter_luid_low", "adapter_luid_high", "supports_fence", "supports_opaque_swizzle", "format_count", "formats", "nv12_flags"}},
	} {
		if got := members(c.name); !slices.Equal(got, c.want) {
			t.Errorf("%s has members %v in ggfx_driver.h, and %v are mirrored here", c.name, got, c.want)
		}
	}

	// Each _nv12 import takes eight arguments, the most call8 passes.
	for _, name := range []string{"ggfx_image_import_iosurface_nv12", "ggfx_image_import_d3d_texture_nv12", "ggfx_image_import_dmabuf_nv12"} {
		m := regexp.MustCompile(`(?s)GgfxStatus ` + name + `\((.*?)\);`).FindStringSubmatch(header)
		if m == nil {
			t.Errorf("ggfx_driver.h declares no %s", name)
		} else if n := strings.Count(m[1], ",") + 1; n != 8 {
			t.Errorf("%s takes %d arguments in ggfx_driver.h, want 8", name, n)
		}
	}
	if m := regexp.MustCompile(`(?s)GgfxStatus ggfx_vulkan_drm_nv12_info\((.*?)\);`).FindStringSubmatch(header); m == nil {
		t.Error("ggfx_driver.h declares no ggfx_vulkan_drm_nv12_info")
	} else if n := strings.Count(m[1], ",") + 1; n != 6 {
		t.Errorf("ggfx_vulkan_drm_nv12_info takes %d arguments in ggfx_driver.h, want 6", n)
	}
}

// goldenBatchV3Header is the 48-byte (16-byte aligned) header of zig/tests/golden/batch_v3.bin.
// Layout:
//
//	[0..8]   magic "GGFXB3\x00\x00"
//	[8..12]  cmd_count (uint32 LE)
//	[12..16] reserved (uint32 LE = 0)
//	[16..24] cmds_len (uint64 LE)
//	[24..32] payload_len (uint64 LE)
//	[32..40] sequence (uint64 LE)
//	[40..48] reserved2 (uint64 LE = 0)
//	[48 .. 48+align16(cmds_len)] cmds bytes (zero-padded to 16B)
//	[48+align16(cmds_len) ..]    payload bytes
var goldenBatchV3Magic = [8]byte{'G', 'G', 'F', 'X', 'B', '3', 0, 0}

func appendStruct[T any](buf *bytes.Buffer, v T) {
	p := unsafe.Slice((*byte)(unsafe.Pointer(&v)), unsafe.Sizeof(v))
	buf.Write(p)
}

// appendGoldenPayload appends data to payload at the next 16-byte boundary and returns its
// offset.
func appendGoldenPayload(payload *bytes.Buffer, data []byte) uint32 {
	pad := align16Up(payload.Len()) - payload.Len()
	for range pad {
		payload.WriteByte(0)
	}
	off := uint32(payload.Len())
	payload.Write(data)
	return off
}

// encodeGoldenBatch lays out a golden batch file: the header documented on
// goldenBatchV3Magic, then cmds and payload, each padded to 16 bytes.
func encodeGoldenBatch(cmdCount uint32, cmds, payload *bytes.Buffer) []byte {
	// Pad payload to 16-byte multiple for tidy file size.
	for payload.Len()%16 != 0 {
		payload.WriteByte(0)
	}

	var out bytes.Buffer
	out.Write(goldenBatchV3Magic[:])
	_ = binary.Write(&out, binary.LittleEndian, cmdCount)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))
	_ = binary.Write(&out, binary.LittleEndian, uint64(cmds.Len()))
	_ = binary.Write(&out, binary.LittleEndian, uint64(payload.Len()))
	_ = binary.Write(&out, binary.LittleEndian, uint64(42)) // deterministic sequence
	_ = binary.Write(&out, binary.LittleEndian, uint64(0))
	out.Write(cmds.Bytes())
	for out.Len()%16 != 0 {
		out.WriteByte(0)
	}
	out.Write(payload.Bytes())
	return out.Bytes()
}

// goldenInternalUniforms returns the internal uniform block the golden batches draw with.
func goldenInternalUniforms() []byte {
	internalBytes := make([]byte, InternalUniformBytes)
	for i := uint32(0); i < InternalUniformDwords; i++ {
		binary.LittleEndian.PutUint32(internalBytes[i*4:], 0x10000000+i)
	}
	return internalBytes
}

func buildGoldenBatchV3() []byte {
	var cmds bytes.Buffer
	var payload bytes.Buffer

	appendPayload := func(data []byte) uint32 {
		return appendGoldenPayload(&payload, data)
	}

	const surfHandle uint64 = (uint64(1) << 32) | 10
	var cmdCount uint32

	// 1. OP_SET_VERTICES (HOST_PTR, empty/zero pointers for deterministic golden file)
	appendStruct(&cmds, CmdSetVertices{
		Hdr: CmdHeader{
			Op:   OpSetVertices,
			Size: uint32(unsafe.Sizeof(CmdSetVertices{})),
		},
	})
	cmdCount++

	// 2. OP_SET_VERTICES (SHARED_ARENA)
	svShared := CmdSetVertices{
		Hdr: CmdHeader{
			Op:    OpSetVertices,
			Flags: VerticesFlagSharedArena,
			Size:  uint32(unsafe.Sizeof(CmdSetVertices{})),
		},
		VertexFloatCount: 12,
		IndexCount:       24,
	}
	*svShared.Shared() = VerticesShared{
		ArenaID: 1,
		VOffset: 0,
		VBytes:  12 * 4,
		IOffset: 48,
		IBytes:  24 * 4,
	}
	appendStruct(&cmds, svShared)
	cmdCount++

	// 3. OP_NEW_IMAGE (RGBA8 + depth)
	appendStruct(&cmds, CmdNewImage{
		Hdr: CmdHeader{
			Op:    OpNewImage,
			Flags: ImageFlagDepth,
			Aux:   uint16(PixelFormatRGBA8),
			Size:  uint32(unsafe.Sizeof(CmdNewImage{})),
		},
		ID:             1,
		Width:          8,
		Height:         4,
		InternalWidth:  16,
		InternalHeight: 16,
	})
	cmdCount++

	// 4. OP_NEW_IMAGE (A8)
	appendStruct(&cmds, CmdNewImage{
		Hdr: CmdHeader{
			Op:   OpNewImage,
			Aux:  uint16(PixelFormatA8),
			Size: uint32(unsafe.Sizeof(CmdNewImage{})),
		},
		ID:             2,
		Width:          4,
		Height:         4,
		InternalWidth:  16,
		InternalHeight: 16,
	})
	cmdCount++

	// 5. OP_NEW_SCREEN_IMAGE (64-bit generational surface handle)
	appendStruct(&cmds, CmdNewScreenImage{
		Hdr: CmdHeader{
			Op:   OpNewScreenImage,
			Size: uint32(unsafe.Sizeof(CmdNewScreenImage{})),
		},
		SurfaceHandle: surfHandle,
		ID:            3,
		Width:         640,
		Height:        480,
	})
	cmdCount++

	// 6. OP_CLEAR_DEPTH
	appendStruct(&cmds, CmdClearDepth{
		Hdr: CmdHeader{
			Op:   OpClearDepth,
			Size: uint32(unsafe.Sizeof(CmdClearDepth{})),
		},
		ImageID: 1,
		Depth:   1.0,
		Rect:    Rect{X0: 0, Y0: 0, X1: 8, Y1: 4},
	})
	cmdCount++

	// 7. OP_WRITE_PIXELS (2 regions to RGBA8 image 1)
	pix0 := make([]byte, 16) // 2x2 RGBA8
	for i := range pix0 {
		pix0[i] = byte(0x10 + i)
	}
	pix1 := make([]byte, 8) // 2x1 RGBA8
	for i := range pix1 {
		pix1[i] = byte(0x20 + i)
	}
	pix0Off := appendPayload(pix0)
	pix1Off := appendPayload(pix1)

	wpRegions := []PixelsRegion{
		{
			Rect:          Rect{X0: 0, Y0: 0, X1: 2, Y1: 2},
			PayloadOffset: pix0Off,
			PayloadLen:    uint32(len(pix0)),
		},
		{
			Rect:          Rect{X0: 2, Y0: 1, X1: 4, Y1: 2},
			PayloadOffset: pix1Off,
			PayloadLen:    uint32(len(pix1)),
		},
	}
	appendStruct(&cmds, CmdWritePixels{
		Hdr: CmdHeader{
			Op:   OpWritePixels,
			Size: uint32(unsafe.Sizeof(CmdWritePixels{}) + uintptr(len(wpRegions))*unsafe.Sizeof(PixelsRegion{})),
		},
		ImageID: 1,
		Count:   uint32(len(wpRegions)),
	})
	for _, r := range wpRegions {
		appendStruct(&cmds, r)
	}
	cmdCount++

	// 8. OP_SET_DAMAGE (2 explicit rects)
	dmgRects := []Rect{
		{X0: 10, Y0: 20, X1: 110, Y1: 120},
		{X0: 200, Y0: 50, X1: 300, Y1: 150},
	}
	appendStruct(&cmds, CmdSetDamage{
		Hdr: CmdHeader{
			Op:   OpSetDamage,
			Size: uint32(unsafe.Sizeof(CmdSetDamage{}) + uintptr(len(dmgRects))*unsafe.Sizeof(Rect{})),
		},
		SurfaceHandle: surfHandle,
		Count:         uint32(len(dmgRects)),
	})
	for _, r := range dmgRects {
		appendStruct(&cmds, r)
	}
	cmdCount++

	// 9. OP_SET_DAMAGE (full damage)
	appendStruct(&cmds, CmdSetDamage{
		Hdr: CmdHeader{
			Op:   OpSetDamage,
			Size: uint32(unsafe.Sizeof(CmdSetDamage{})),
		},
		SurfaceHandle: surfHandle,
		Count:         DamageFull,
	})
	cmdCount++

	// 10. OP_DRAW_TRIANGLES (internal + 4 user uniform dwords, RenderState, 2 draw regions)
	internalBytes := goldenInternalUniforms()
	userBytes := make([]byte, 4*4)
	for i := uint32(0); i < 4; i++ {
		binary.LittleEndian.PutUint32(userBytes[i*4:], 0xDEAD0001+i)
	}
	internalOff := appendPayload(internalBytes)
	userOff := appendPayload(userBytes)

	drawRegions := []DrawRegion{
		{Rect: Rect{X0: 0, Y0: 0, X1: 320, Y1: 240}, IndexCount: 6},
		{Rect: Rect{X0: 320, Y0: 240, X1: 640, Y1: 480}, IndexCount: 12},
	}
	appendStruct(&cmds, CmdDrawTriangles{
		Hdr: CmdHeader{
			Op:   OpDrawTriangles,
			Size: uint32(unsafe.Sizeof(CmdDrawTriangles{}) + uintptr(len(drawRegions))*unsafe.Sizeof(DrawRegion{})),
		},
		DstID:           3,
		ShaderID:        7,
		SrcIDs:          [MaxSrcImages]uint32{1, 2, 0, 0},
		IndexOffset:     6,
		RegionCount:     uint32(len(drawRegions)),
		Blend:           Blend{SrcRGB: 1, SrcA: 1, DstRGB: 5, DstA: 5, OpRGB: 0, OpA: 0},
		InternalVersion: 101,
		UserVersion:     202,
		InternalOffset:  internalOff,
		UserOffset:      userOff,
		UserDwords:      4,
		RenderState:     RenderState{DepthFunc: DepthFuncLessEqual, DepthWrite: 1, CullMode: CullBack},
	})
	for _, r := range drawRegions {
		appendStruct(&cmds, r)
	}
	cmdCount++

	// 11. OP_DISPOSE_IMAGE
	appendStruct(&cmds, CmdDisposeImage{
		Hdr: CmdHeader{
			Op:   OpDisposeImage,
			Size: uint32(unsafe.Sizeof(CmdDisposeImage{})),
		},
		ID: 2,
	})
	cmdCount++

	// 12. OP_DISPOSE_SHADER
	appendStruct(&cmds, CmdDisposeShader{
		Hdr: CmdHeader{
			Op:   OpDisposeShader,
			Size: uint32(unsafe.Sizeof(CmdDisposeShader{})),
		},
		ID: 7,
	})
	cmdCount++

	// 13. OP_DISPOSE_SURFACE
	appendStruct(&cmds, CmdDisposeSurface{
		Hdr: CmdHeader{
			Op:   OpDisposeSurface,
			Size: uint32(unsafe.Sizeof(CmdDisposeSurface{})),
		},
		SurfaceHandle: surfHandle,
	})
	cmdCount++

	return encodeGoldenBatch(cmdCount, &cmds, &payload)
}

// buildGoldenBatchQuadsV3 builds zig/tests/golden/batch_quads_v3.bin: the instanced quad
// opcodes, which batch_v3.bin predates. The Zig side replays it with shader 7 (2D) and shared
// upload arena 1.
func buildGoldenBatchQuadsV3() []byte {
	var cmds bytes.Buffer
	var payload bytes.Buffer
	var cmdCount uint32

	// 1. OP_NEW_IMAGE (RGBA8 destination)
	appendStruct(&cmds, CmdNewImage{
		Hdr: CmdHeader{
			Op:   OpNewImage,
			Aux:  uint16(PixelFormatRGBA8),
			Size: uint32(unsafe.Sizeof(CmdNewImage{})),
		},
		ID:     1,
		Width:  16,
		Height: 16,
	})
	cmdCount++

	// 2. OP_SET_QUADS (HOST_PTR, empty: binds nothing, keeps the file deterministic)
	appendStruct(&cmds, CmdSetQuads{
		Hdr: CmdHeader{
			Op:   OpSetQuads,
			Size: uint32(unsafe.Sizeof(CmdSetQuads{})),
		},
	})
	cmdCount++

	// 3. OP_SET_QUADS (SHARED_ARENA, 3 quads at offset 64)
	sq := CmdSetQuads{
		Hdr: CmdHeader{
			Op:    OpSetQuads,
			Flags: QuadsFlagSharedArena,
			Size:  uint32(unsafe.Sizeof(CmdSetQuads{})),
		},
		QuadCount: 3,
	}
	*sq.Shared() = QuadsShared{
		ArenaID: 1,
		Offset:  64,
		Bytes:   3 * graphics.QuadInstanceBytes,
	}
	appendStruct(&cmds, sq)
	cmdCount++

	// 4. OP_DRAW_QUADS (quads [1, 3) in 2 regions)
	internalOff := appendGoldenPayload(&payload, goldenInternalUniforms())
	regions := []DrawRegion{
		{Rect: Rect{X0: 0, Y0: 0, X1: 8, Y1: 16}, IndexCount: 1},
		{Rect: Rect{X0: 8, Y0: 0, X1: 16, Y1: 16}, IndexCount: 1},
	}
	appendStruct(&cmds, CmdDrawTriangles{
		Hdr: CmdHeader{
			Op:   OpDrawQuads,
			Size: uint32(unsafe.Sizeof(CmdDrawTriangles{}) + uintptr(len(regions))*unsafe.Sizeof(DrawRegion{})),
		},
		DstID:           1,
		ShaderID:        7,
		IndexOffset:     1,
		RegionCount:     uint32(len(regions)),
		Blend:           Blend{SrcRGB: 1, SrcA: 1, DstRGB: 5, DstA: 5},
		InternalVersion: 303,
		InternalOffset:  internalOff,
	})
	for _, r := range regions {
		appendStruct(&cmds, r)
	}
	cmdCount++

	return encodeGoldenBatch(cmdCount, &cmds, &payload)
}

func TestGoldenBatchV3(t *testing.T) {
	checkGoldenBatch(t, "batch_v3.bin", buildGoldenBatchV3())
}

func TestGoldenBatchQuadsV3(t *testing.T) {
	checkGoldenBatch(t, "batch_quads_v3.bin", buildGoldenBatchQuadsV3())
}

func checkGoldenBatch(t *testing.T, name string, want []byte) {
	t.Helper()
	goldenPath := filepath.Join("..", "..", "..", "zig", "tests", "golden", name)

	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatalf("mkdir golden dir: %v", err)
		}
		if err := os.WriteFile(goldenPath, want, 0o644); err != nil {
			t.Fatalf("write golden batch: %v", err)
		}
		t.Logf("updated %s (%d bytes)", goldenPath, len(want))
		return
	}

	got, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s (run with -update to generate): %v", goldenPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("golden batch mismatch (%d vs %d bytes); run go test -update to regenerate", len(got), len(want))
	}
}
