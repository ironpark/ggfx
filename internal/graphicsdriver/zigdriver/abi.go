//go:build ((darwin && !ios) || windows || (linux && !android)) && (amd64 || arm64)

package zigdriver

import (
	"structs"
	"unsafe"
)

const DriverABIVersion uint32 = 3

// Status codes returned by the Zig driver C ABI (GgfxStatus).
const (
	StatusOK                    int32 = 0
	StatusErrInvalidArgument    int32 = 1
	StatusErrABIMismatch        int32 = 2
	StatusErrBackendUnavailable int32 = 3
	StatusErrOutOfMemory        int32 = 4
	StatusErrDeviceLost         int32 = 5
	StatusErrUnknownHandle      int32 = 6
	StatusErrDuplicateHandle    int32 = 7
	StatusErrShaderCompile      int32 = 8
	StatusErrUnsupported        int32 = 9
	StatusErrMalformedBatch     int32 = 10
	StatusErrSurfaceLost        int32 = 11
	StatusErrInternal           int32 = 12
	StatusErrLeakDetected       int32 = 13
)

// Backend identifiers (GgfxBackend).
const (
	BackendAuto   uint32 = 0
	BackendMetal  uint32 = 1
	BackendDX12   uint32 = 2
	BackendVulkan uint32 = 3
	BackendNull   uint32 = 255
)

// Flush modes (matches graphicsdriver.FlushMode).
const (
	FlushIntermediate uint32 = 0
	FlushEndFrame     uint32 = 1
	FlushPresent      uint32 = 2
)

// Pixel formats (matches graphicsdriver.PixelFormat).
const (
	PixelFormatRGBA8 uint32 = 0
	PixelFormatA8    uint32 = 1
)

// Shader formats.
const (
	ShaderFormatMSL   uint32 = 1
	ShaderFormatHLSL  uint32 = 2
	ShaderFormatDXBC  uint32 = 3
	ShaderFormatDXIL  uint32 = 4
	ShaderFormatSPIRV uint32 = 5
)

// Surface kinds.
const (
	SurfaceKindNSView  uint32 = 1
	SurfaceKindHWND    uint32 = 2
	SurfaceKindX11     uint32 = 3
	SurfaceKindWayland uint32 = 4
)

// Main-thread presentation modes.
const (
	MainThreadInline   uint32 = 0
	MainThreadDeferred uint32 = 1
	MainThreadDispatch uint32 = 2
)

// Native surface pixel formats.
const (
	NativeFormatBGRA8 uint32 = 1
	NativeFormatRGBA8 uint32 = 2
)

// Command opcodes.
const (
	OpSetVertices    uint8 = 1
	OpNewImage       uint8 = 2
	OpNewScreenImage uint8 = 3
	OpDisposeImage   uint8 = 4
	OpDisposeShader  uint8 = 5
	OpDisposeSurface uint8 = 6
	OpWritePixels    uint8 = 7
	OpDrawTriangles  uint8 = 8
	OpSetDamage      uint8 = 9
	OpClearDepth     uint8 = 10
	OpSetQuads       uint8 = 11
	OpDrawQuads      uint8 = 12
)

// Depth comparison functions (RenderState.DepthFunc).
const (
	DepthFuncNone         uint8 = 0
	DepthFuncLess         uint8 = 1
	DepthFuncLessEqual    uint8 = 2
	DepthFuncGreater      uint8 = 3
	DepthFuncGreaterEqual uint8 = 4
	DepthFuncEqual        uint8 = 5
	DepthFuncAlways       uint8 = 6
)

// Face culling modes (RenderState.CullMode).
const (
	CullNone  uint8 = 0
	CullBack  uint8 = 1
	CullFront uint8 = 2
)

// DeviceOptions.Flags bits.
const (
	DeviceFlagDebug            uint32 = 1 << 0
	DeviceFlagWARP             uint32 = 1 << 1
	DeviceFlagDRED             uint32 = 1 << 2
	DeviceFlagMetalNoIOSurface uint32 = 1 << 3
	DeviceFlagLowPower         uint32 = 1 << 4
	DeviceFlagAllowDXIL        uint32 = 1 << 5
)

// DriverCaps.Flags bits.
const (
	CapFlagFlipsY              uint32 = 1 << 0
	CapFlagSupportsA8          uint32 = 1 << 1
	CapFlagNeedsClearingScreen uint32 = 1 << 2
	CapFlagDirectComposition   uint32 = 1 << 3
	CapFlagUnifiedMemory       uint32 = 1 << 4
	CapFlagKeptSurfaces        uint32 = 1 << 5
	CapFlagDamageSurfaces      uint32 = 1 << 6
	CapFlagSharedUploadArena   uint32 = 1 << 7
	CapFlagSupports3D          uint32 = 1 << 8
	CapFlagInstancedQuads      uint32 = 1 << 9
)

// UploadArena.Flags bits.
const (
	ArenaFlagGPUMapped uint32 = 1 << 0
	ArenaFlagCoherent  uint32 = 1 << 1
)

// SubmitResult.Flags bits.
const (
	ResultFlagOccluded               uint32 = 1 << 0
	ResultFlagNeedsMainThreadPresent uint32 = 1 << 1
	ResultFlagCompositionFailed      uint32 = 1 << 2
)

// ShaderDesc.Flags bits.
const (
	ShaderFlagFragmentReadsInternal uint32 = 1 << 0
	ShaderFlagIs3D                  uint32 = 1 << 1
	ShaderFlagVertexReadsUser       uint32 = 1 << 2
)

// CmdNewImage.Hdr.Flags bits.
const (
	ImageFlagDepth uint8 = 1 << 0
)

// CmdSetVertices.Hdr.Flags / CmdSetQuads.Hdr.Flags bits.
const (
	VerticesFlagSharedArena uint8 = 1 << 0
	QuadsFlagSharedArena    uint8 = 1 << 0
)

// SurfaceDesc.Flags bits.
const (
	SurfaceFlagTransparent uint32 = 1 << 0
)

// SurfaceCaps.Flags bits.
const (
	SurfaceCapFlagFlipsY      uint32 = 1 << 0
	SurfaceCapFlagReadable    uint32 = 1 << 1
	SurfaceCapFlagKept        uint32 = 1 << 2
	SurfaceCapFlagDamage      uint32 = 1 << 3
	SurfaceCapFlagWindowState uint32 = 1 << 4
)

// Window state flags.
const (
	WindowStateLiveResizing uint32 = 1 << 0
	WindowStateFullscreen   uint32 = 1 << 1
	WindowStateHidden       uint32 = 1 << 2
)

// IOSurfaceDesc.Flags / D3DTextureDesc.Flags bits.
const (
	ExternalImageFlagOpaque uint32 = 1 << 0
)

// MetalExternalInfo.NV12Flags / DX12ExternalInfo.NV12Flags bits (GGFX_EXTERNAL_NV12_FLAG_*).
const (
	// externalNV12FlagSupported says the device imports NV12 through the _nv12 export.
	externalNV12FlagSupported uint32 = 1 << 0
)

// drmFormatNV12 is GGFX_DRM_FORMAT_NV12, 'NV12': the one format ggfx_vulkan_drm_nv12_info
// lists the modifiers of.
const drmFormatNV12 uint32 = 0x3231564e

// ExternalNV12Out.YUVMatrix values (GGFX_YUV_MATRIX_*): the matrix the surface's own metadata
// names, or yuvMatrixDefault where it names none.
const (
	yuvMatrixDefault uint32 = 0
	yuvMatrixBT601   uint32 = 1
	yuvMatrixBT709   uint32 = 2
	yuvMatrixBT2020  uint32 = 3
)

// ExternalNV12Out.YUVRange values (GGFX_YUV_RANGE_*): the range the surface's own metadata
// names, or yuvRangeDefault where it names none.
const (
	yuvRangeDefault uint32 = 0
	yuvRangeLimited uint32 = 1
	yuvRangeFull    uint32 = 2
)

// Miscellaneous ABI constants.
const (
	DamageFull            uint32 = 0xFFFFFFFF
	InternalUniformDwords uint32 = 72
	InternalUniformBytes  uint32 = InternalUniformDwords * 4
	MaxUserUniformDwords  uint32 = 16384
	MaxSrcImages                 = 4
	DMABufMaxPlanes              = 4
	DRMFormatModInvalid   uint64 = 0x00ffffffffffffff
	ExternalMaxFormats           = 8
)

// Rect mirrors GgfxRect (16 B).
type Rect struct {
	_  structs.HostLayout
	X0 int32
	Y0 int32
	X1 int32
	Y1 int32
}

// Blend mirrors GgfxBlend (6 B).
type Blend struct {
	_      structs.HostLayout
	SrcRGB uint8
	SrcA   uint8
	DstRGB uint8
	DstA   uint8
	OpRGB  uint8
	OpA    uint8
}

// RenderState mirrors GgfxRenderState (4 B).
type RenderState struct {
	_          structs.HostLayout
	DepthFunc  uint8
	DepthWrite uint8
	CullMode   uint8
	Reserved   uint8
}

// DeviceOptions mirrors GgfxDeviceOptions (48 B).
type DeviceOptions struct {
	_              structs.HostLayout
	StructSize     uint32
	ABIVersion     uint32
	Backend        uint32
	ColorSpace     uint32
	Flags          uint32
	FramesInFlight uint32
	DXFeatureLevel uint32
	MainThreadMode uint32
	Reserved       [2]uint64
}

// DriverCaps mirrors GgfxDriverCaps (112 B).
type DriverCaps struct {
	_                   structs.HostLayout
	StructSize          uint32
	Backend             uint32
	MaxImageSize        uint32
	Flags               uint32
	ShaderFormat        uint32
	ShaderVersion       uint32
	ColorSpace          uint32
	FramesInFlight      uint32
	DeviceName          [64]byte
	MaxUploadArenaBytes uint64
	VertexAlignment     uint32
	Reserved0           uint32
}

// CmdHeader mirrors GgfxCmdHeader (8 B).
type CmdHeader struct {
	_     structs.HostLayout
	Op    uint8
	Flags uint8
	Aux   uint16
	Size  uint32
}

// Batch mirrors GgfxBatch (48 B).
type Batch struct {
	_          structs.HostLayout
	StructSize uint32
	CmdCount   uint32
	Cmds       uintptr
	CmdsLen    uint64
	Payload    uintptr
	PayloadLen uint64
	Sequence   uint64
}

// SubmitResult mirrors GgfxSubmitResult (24 B).
type SubmitResult struct {
	_                 structs.HostLayout
	Flags             uint32
	PresentedSurfaces uint32
	CompletedFrames   uint64
	Reserved          uint64
}

// ShaderStage mirrors GgfxShaderStage (32 B).
type ShaderStage struct {
	_        structs.HostLayout
	Code     uintptr
	CodeLen  uint64
	Entry    uintptr
	EntryLen uint32
	Reserved uint32
}

// ShaderDesc mirrors GgfxShaderDesc (88 B).
type ShaderDesc struct {
	_                 structs.HostLayout
	StructSize        uint32
	Format            uint32
	TextureCount      uint32
	UserUniformDwords uint32
	Flags             uint32
	Reserved          uint32
	Vertex            ShaderStage
	Fragment          ShaderStage
}

// SurfaceDesc mirrors GgfxSurfaceDesc (40 B).
type SurfaceDesc struct {
	_          structs.HostLayout
	StructSize uint32
	Kind       uint32
	Flags      uint32
	Reserved   uint32
	Handle1    uint64
	Handle2    uint64
	WidthHint  uint32
	HeightHint uint32
}

// SurfaceCaps mirrors GgfxSurfaceCaps (16 B).
type SurfaceCaps struct {
	_            structs.HostLayout
	StructSize   uint32
	Flags        uint32
	NativeFormat uint32
	Reserved     uint32
}

// ReadRegion mirrors GgfxReadRegion (32 B).
type ReadRegion struct {
	_      structs.HostLayout
	Rect   Rect
	Dst    uintptr
	DstLen uint64
}

// DebugStats mirrors GgfxDebugStats (64 B).
type DebugStats struct {
	_             structs.HostLayout
	LiveImages    uint64
	LiveShaders   uint64
	LiveSurfaces  uint64
	LivePipelines uint64
	Submits       uint64
	Draws         uint64
	BindsSkipped  uint64
	UploadedBytes uint64
}

// memoryStatsDeviceAllocated is GGFX_MEMORY_STATS_DEVICE_ALLOCATED.
const memoryStatsDeviceAllocated uint32 = 1 << 0

// NativeLoop kinds, mirroring GGFX_NATIVE_LOOP_*.
const (
	NativeLoopRotate uint32 = 0
	NativeLoopPulse  uint32 = 1
	NativeLoopHop    uint32 = 2
)

// NativeLoop mirrors GgfxNativeLoop (120 B).
type NativeLoop struct {
	_            structs.HostLayout
	ID           uint64
	Bounds       Rect
	Clip         Rect
	Scale        float64
	SpriteID     uint64
	Sprite       unsafe.Pointer
	SpriteWidth  uint32
	SpriteHeight uint32
	SpriteStride uint32
	Color        [4]uint8
	ClipRadius   float32
	CornerRadius float32
	Kind         uint32
	MinOpacity   float32
	PeriodNs     uint64
	PhaseNs      uint64
	HopPx        float32
	Reserved     uint32
}

// Motion properties, mirroring GGFX_MOTION_*: what of a layer a track moves.
const (
	MotionOpacity       uint8 = 0
	MotionTranslateX    uint8 = 1
	MotionTranslateY    uint8 = 2
	MotionScale         uint8 = 3
	MotionScaleX        uint8 = 4
	MotionScaleY        uint8 = 5
	MotionRotate        uint8 = 6
	MotionFrame         uint8 = 7
	MotionPropertyCount uint8 = 8
)

// MotionEase kinds, mirroring GGFX_MOTION_EASE_*.
const (
	MotionEaseLinear uint32 = 0
	MotionEaseStep   uint32 = 1
	MotionEaseBezier uint32 = 2
)

// MotionTrack flags, mirroring GGFX_MOTION_TRACK_*.
const (
	MotionTrackAlternate uint8 = 1 << 0
	MotionTrackHold      uint8 = 1 << 1
	MotionTrackKeepPhase uint8 = 1 << 2
)

// MotionLayer content kinds, mirroring GGFX_MOTION_CONTENT_*.
const (
	MotionContentNone   uint32 = 0
	MotionContentRect   uint32 = 1
	MotionContentSprite uint32 = 2
	MotionContentImage  uint32 = 3
	MotionContentFrames uint32 = 4
)

// MotionFramePixels mirrors GgfxMotionFrame (16 B): one frame of MotionContentFrames, which
// MotionLayer.Sprite then points at SpriteStride of.
type MotionFramePixels struct {
	_        structs.HostLayout
	Pixels   unsafe.Pointer
	Stride   uint32
	Reserved uint32
}

// What ggfx_surface_motion_caps reports, mirroring GGFX_MOTION_CAPS_*.
const (
	MotionCapsTracks          uint32 = 1 << 0
	MotionCapsImages          uint32 = 1 << 1
	MotionCapsCommitNow       uint32 = 1 << 2
	MotionCapsFrames          uint32 = 1 << 3
	MotionCapsClipFade        uint32 = 1 << 4
	MotionCapsResidentSprites uint32 = 1 << 5
)

// MotionCommitNow is GGFX_MOTION_COMMIT_NOW, a flag of ggfx_surface_set_motion_layers.
const MotionCommitNow uint32 = 1 << 0

// MotionEase mirrors GgfxMotionEase (20 B).
type MotionEase struct {
	_              structs.HostLayout
	Kind           uint32
	X1, Y1, X2, Y2 float32
}

// MotionTrack mirrors GgfxMotionTrack (56 B).
type MotionTrack struct {
	_          structs.HostLayout
	Values     unsafe.Pointer
	Times      unsafe.Pointer
	Eases      unsafe.Pointer
	Count      uint32
	Property   uint8
	Flags      uint8
	Reserved   uint16
	DurationNs uint64
	Repeat     float64
	BeginNs    int64
}

// MotionLayer is the original 128-byte prefix of GgfxMotionLayer.
type MotionLayer struct {
	_             structs.HostLayout
	ID            uint64
	Parent        uint64
	Frame         Rect
	Clip          Rect
	Scale         float64
	AnchorX       float32
	AnchorY       float32
	ClipRadius    float32
	CornerRadius  float32
	Color         [4]uint8
	Content       uint32
	SpriteID      uint64
	SpriteVersion uint64
	Sprite        unsafe.Pointer
	SpriteWidth   uint32
	SpriteHeight  uint32
	SpriteStride  uint32
	TrackCount    uint32
	Tracks        unsafe.Pointer
}

// motionLayerWithFade mirrors GgfxMotionLayer on drivers with MotionCapsClipFade.
type motionLayerWithFade struct {
	_ structs.HostLayout
	MotionLayer
	ClipFade [4]float32
}

// MemoryStats mirrors GgfxMemoryStats (104 B).
type MemoryStats struct {
	_                    structs.HostLayout
	StructSize           uint32
	Flags                uint32
	DeviceAllocatedBytes uint64
	ImageBytes           uint64
	ImageCount           uint64
	ReleasedImageBytes   uint64
	PooledBufferBytes    uint64
	PooledBufferCount    uint64
	InFlightBufferBytes  uint64
	InFlightBufferCount  uint64
	InFlightSubmissions  uint64
	UploadArenaBytes     uint64
	ReadbackBufferBytes  uint64
	CommittedCmdBuffers  uint64
}

// UploadArena mirrors GgfxUploadArena (40 B).
// Reserved carries an optional uniform-buffer offset alignment (power of 2, >= 16);
// 0 falls back to Alignment.
type UploadArena struct {
	_                 structs.HostLayout
	StructSize        uint32
	ArenaID           uint32
	Ptr               uintptr
	Capacity          uint64
	Alignment         uint32
	Flags             uint32
	RowPitchAlignment uint32
	Reserved          uint32
}

// DMABufPlane mirrors GgfxDMABufPlane (24 B).
type DMABufPlane struct {
	_        structs.HostLayout
	FD       int32
	Stride   uint32
	Offset   uint32
	Reserved uint32
	Modifier uint64
}

// DMABufDesc mirrors GgfxDMABufDesc (120 B).
type DMABufDesc struct {
	_          structs.HostLayout
	StructSize uint32
	Width      uint32
	Height     uint32
	FourCC     uint32
	SyncFileFD int32
	PlaneCount uint32
	Planes     [DMABufMaxPlanes]DMABufPlane
}

// VulkanDRMModifier mirrors GgfxVulkanDRMModifier (16 B).
type VulkanDRMModifier struct {
	_        structs.HostLayout
	FourCC   uint32
	Reserved uint32
	Modifier uint64
}

// VulkanDRMInfo mirrors GgfxVulkanDRMInfo (32 B).
type VulkanDRMInfo struct {
	_             structs.HostLayout
	StructSize    uint32
	Available     uint32
	HasRender     uint32
	ModifierCount uint32
	RenderMajor   int64
	RenderMinor   int64
}

// MetalExternalInfo mirrors GgfxMetalExternalInfo (56 B, align 4).
type MetalExternalInfo struct {
	_                   structs.HostLayout
	StructSize          uint32
	Available           uint32
	SupportsOpaque      uint32
	SupportsSharedEvent uint32
	FormatCount         uint32
	Formats             [ExternalMaxFormats]uint32 // never an NV12 format
	// NV12Flags is where a reserved field was, which a driver without NV12 leaves 0.
	NV12Flags uint32
}

// IOSurfaceDesc mirrors GgfxIOSurfaceDesc (32 B, align 8).
type IOSurfaceDesc struct {
	_                structs.HostLayout
	StructSize       uint32
	Flags            uint32
	Surface          uint64
	SharedEvent      uint64
	SharedEventValue uint64
}

// DX12ExternalInfo mirrors GgfxDX12ExternalInfo (64 B, align 4).
type DX12ExternalInfo struct {
	_                     structs.HostLayout
	StructSize            uint32
	Available             uint32
	AdapterLUIDLow        uint32
	AdapterLUIDHigh       int32
	SupportsFence         uint32
	SupportsOpaqueSwizzle uint32
	FormatCount           uint32
	Formats               [ExternalMaxFormats]uint32 // never DXGI_FORMAT_NV12
	// NV12Flags is where a reserved field was, which a driver without NV12 leaves 0.
	NV12Flags uint32
}

// D3DTextureDesc mirrors GgfxD3DTextureDesc (32 B, align 8).
type D3DTextureDesc struct {
	_          structs.HostLayout
	StructSize uint32
	Flags      uint32
	Handle     uint64
	Fence      uint64
	FenceValue uint64
}

// ExternalNV12Out mirrors GgfxExternalNV12Out (32 B, align 4): what one of the three _nv12
// imports imported. The caller sets StructSize, and the driver writes the rest on success alone.
type ExternalNV12Out struct {
	_          structs.HostLayout
	StructSize uint32
	Width      uint32 // luma width, > 0
	Height     uint32 // luma height, > 0
	UVWidth    uint32 // (Width+1)/2, or 0 for an image of one plane
	UVHeight   uint32 // (Height+1)/2, or 0 for an image of one plane
	YUVMatrix  uint32 // yuvMatrix*
	YUVRange   uint32 // yuvRange*
	Reserved   uint32
}

// VerticesHost mirrors GgfxVerticesHost (24 B).
type VerticesHost struct {
	_        structs.HostLayout
	Vertices uintptr
	Indices  uintptr
	Reserved uint64
}

// VerticesShared mirrors GgfxVerticesShared (24 B).
type VerticesShared struct {
	_        structs.HostLayout
	ArenaID  uint32
	VOffset  uint32
	VBytes   uint32
	IOffset  uint32
	IBytes   uint32
	Reserved uint32
}

// CmdSetVertices mirrors GgfxCmdSetVertices (40 B).
// Data stores either VerticesHost (when Hdr.Flags&VerticesFlagSharedArena == 0)
// or VerticesShared (when Hdr.Flags&VerticesFlagSharedArena != 0).
type CmdSetVertices struct {
	_                structs.HostLayout
	Hdr              CmdHeader
	VertexFloatCount uint32
	IndexCount       uint32
	Data             [3]uint64
}

// Host returns the VerticesHost union view into c.Data.
func (c *CmdSetVertices) Host() *VerticesHost {
	return (*VerticesHost)(unsafe.Pointer(&c.Data[0]))
}

// Shared returns the VerticesShared union view into c.Data.
func (c *CmdSetVertices) Shared() *VerticesShared {
	return (*VerticesShared)(unsafe.Pointer(&c.Data[0]))
}

// QuadsHost mirrors GgfxQuadsHost (16 B).
type QuadsHost struct {
	_        structs.HostLayout
	Quads    uintptr
	Reserved uint64
}

// QuadsShared mirrors GgfxQuadsShared (16 B).
type QuadsShared struct {
	_        structs.HostLayout
	ArenaID  uint32
	Offset   uint32
	Bytes    uint32
	Reserved uint32
}

// CmdSetQuads mirrors GgfxCmdSetQuads (32 B).
type CmdSetQuads struct {
	_         structs.HostLayout
	Hdr       CmdHeader
	QuadCount uint32
	Reserved  uint32
	Data      [2]uint64
}

// Host returns the QuadsHost union view into c.Data.
func (c *CmdSetQuads) Host() *QuadsHost {
	return (*QuadsHost)(unsafe.Pointer(&c.Data[0]))
}

// Shared returns the QuadsShared union view into c.Data.
func (c *CmdSetQuads) Shared() *QuadsShared {
	return (*QuadsShared)(unsafe.Pointer(&c.Data[0]))
}

// CmdNewImage mirrors GgfxCmdNewImage (32 B).
type CmdNewImage struct {
	_              structs.HostLayout
	Hdr            CmdHeader
	ID             uint32
	Width          uint32
	Height         uint32
	InternalWidth  uint32
	InternalHeight uint32
	Reserved       uint32
}

// CmdNewScreenImage mirrors GgfxCmdNewScreenImage (32 B).
type CmdNewScreenImage struct {
	_             structs.HostLayout
	Hdr           CmdHeader
	SurfaceHandle uint64
	ID            uint32
	Width         uint32
	Height        uint32
	Reserved      uint32
}

// CmdDisposeImage mirrors GgfxCmdDisposeImage (16 B).
type CmdDisposeImage struct {
	_        structs.HostLayout
	Hdr      CmdHeader
	ID       uint32
	Reserved uint32
}

// CmdDisposeShader mirrors GgfxCmdDisposeShader (16 B).
type CmdDisposeShader struct {
	_        structs.HostLayout
	Hdr      CmdHeader
	ID       uint32
	Reserved uint32
}

// CmdDisposeSurface mirrors GgfxCmdDisposeSurface (16 B).
type CmdDisposeSurface struct {
	_             structs.HostLayout
	Hdr           CmdHeader
	SurfaceHandle uint64
}

// PixelsRegion mirrors GgfxPixelsRegion (24 B).
type PixelsRegion struct {
	_             structs.HostLayout
	Rect          Rect
	PayloadOffset uint32
	PayloadLen    uint32
}

// CmdWritePixels mirrors GgfxCmdWritePixels (16 B, followed by PixelsRegion[Count]).
type CmdWritePixels struct {
	_       structs.HostLayout
	Hdr     CmdHeader
	ImageID uint32
	Count   uint32
}

// DrawRegion mirrors GgfxDrawRegion (24 B).
type DrawRegion struct {
	_          structs.HostLayout
	Rect       Rect
	IndexCount uint32
	Reserved   uint32
}

// CmdDrawTriangles mirrors GgfxCmdDrawTriangles (80 B, followed by DrawRegion[RegionCount]).
type CmdDrawTriangles struct {
	_               structs.HostLayout
	Hdr             CmdHeader
	DstID           uint32
	ShaderID        uint32
	SrcIDs          [MaxSrcImages]uint32
	IndexOffset     uint32
	RegionCount     uint32
	Blend           Blend
	Reserved0       uint16
	InternalVersion uint64
	UserVersion     uint64
	InternalOffset  uint32
	UserOffset      uint32
	UserDwords      uint32
	RenderState     RenderState
}

// CmdSetDamage mirrors GgfxCmdSetDamage (24 B, followed by Rect[Count] unless Count == DamageFull).
type CmdSetDamage struct {
	_             structs.HostLayout
	Hdr           CmdHeader
	SurfaceHandle uint64
	Count         uint32
	Reserved      uint32
}

// CmdClearDepth mirrors GgfxCmdClearDepth (32 B).
type CmdClearDepth struct {
	_       structs.HostLayout
	Hdr     CmdHeader
	ImageID uint32
	Depth   float32
	Rect    Rect
}

// Compile-time exact-size assertions matching zig/include/ggfx_driver.h and zig/src/abi.zig.
const (
	_ = uint(unsafe.Sizeof(Rect{}) - 16)
	_ = uint(16 - unsafe.Sizeof(Rect{}))

	_ = uint(unsafe.Sizeof(Blend{}) - 6)
	_ = uint(6 - unsafe.Sizeof(Blend{}))

	_ = uint(unsafe.Sizeof(RenderState{}) - 4)
	_ = uint(4 - unsafe.Sizeof(RenderState{}))

	_ = uint(unsafe.Sizeof(DeviceOptions{}) - 48)
	_ = uint(48 - unsafe.Sizeof(DeviceOptions{}))

	_ = uint(unsafe.Sizeof(DriverCaps{}) - 112)
	_ = uint(112 - unsafe.Sizeof(DriverCaps{}))

	_ = uint(unsafe.Sizeof(CmdHeader{}) - 8)
	_ = uint(8 - unsafe.Sizeof(CmdHeader{}))

	_ = uint(unsafe.Sizeof(Batch{}) - 48)
	_ = uint(48 - unsafe.Sizeof(Batch{}))

	_ = uint(unsafe.Sizeof(SubmitResult{}) - 24)
	_ = uint(24 - unsafe.Sizeof(SubmitResult{}))

	_ = uint(unsafe.Sizeof(ShaderStage{}) - 32)
	_ = uint(32 - unsafe.Sizeof(ShaderStage{}))

	_ = uint(unsafe.Sizeof(ShaderDesc{}) - 88)
	_ = uint(88 - unsafe.Sizeof(ShaderDesc{}))

	_ = uint(unsafe.Sizeof(SurfaceDesc{}) - 40)
	_ = uint(40 - unsafe.Sizeof(SurfaceDesc{}))

	_ = uint(unsafe.Sizeof(SurfaceCaps{}) - 16)
	_ = uint(16 - unsafe.Sizeof(SurfaceCaps{}))

	_ = uint(unsafe.Sizeof(ReadRegion{}) - 32)
	_ = uint(32 - unsafe.Sizeof(ReadRegion{}))

	_ = uint(unsafe.Sizeof(DebugStats{}) - 64)
	_ = uint(64 - unsafe.Sizeof(DebugStats{}))

	_ = uint(unsafe.Sizeof(NativeLoop{}) - 120)
	_ = uint(120 - unsafe.Sizeof(NativeLoop{}))
	_ = uint(unsafe.Sizeof(MotionEase{}) - 20)
	_ = uint(20 - unsafe.Sizeof(MotionEase{}))
	_ = uint(unsafe.Sizeof(MotionTrack{}) - 56)
	_ = uint(56 - unsafe.Sizeof(MotionTrack{}))
	_ = uint(unsafe.Sizeof(MotionLayer{}) - 128)
	_ = uint(128 - unsafe.Sizeof(MotionLayer{}))
	_ = uint(unsafe.Sizeof(MemoryStats{}) - 104)
	_ = uint(104 - unsafe.Sizeof(MemoryStats{}))

	_ = uint(unsafe.Sizeof(UploadArena{}) - 40)
	_ = uint(40 - unsafe.Sizeof(UploadArena{}))

	_ = uint(unsafe.Sizeof(DMABufPlane{}) - 24)
	_ = uint(24 - unsafe.Sizeof(DMABufPlane{}))

	_ = uint(unsafe.Sizeof(DMABufDesc{}) - 120)
	_ = uint(120 - unsafe.Sizeof(DMABufDesc{}))

	_ = uint(unsafe.Sizeof(VulkanDRMModifier{}) - 16)
	_ = uint(16 - unsafe.Sizeof(VulkanDRMModifier{}))

	_ = uint(unsafe.Sizeof(VulkanDRMInfo{}) - 32)
	_ = uint(32 - unsafe.Sizeof(VulkanDRMInfo{}))

	_ = uint(unsafe.Sizeof(MetalExternalInfo{}) - 56)
	_ = uint(56 - unsafe.Sizeof(MetalExternalInfo{}))
	_ = uint(unsafe.Alignof(MetalExternalInfo{}) - 4)
	_ = uint(4 - unsafe.Alignof(MetalExternalInfo{}))

	_ = uint(unsafe.Sizeof(IOSurfaceDesc{}) - 32)
	_ = uint(32 - unsafe.Sizeof(IOSurfaceDesc{}))
	_ = uint(unsafe.Alignof(IOSurfaceDesc{}) - 8)
	_ = uint(8 - unsafe.Alignof(IOSurfaceDesc{}))

	_ = uint(unsafe.Sizeof(DX12ExternalInfo{}) - 64)
	_ = uint(64 - unsafe.Sizeof(DX12ExternalInfo{}))
	_ = uint(unsafe.Alignof(DX12ExternalInfo{}) - 4)
	_ = uint(4 - unsafe.Alignof(DX12ExternalInfo{}))

	_ = uint(unsafe.Sizeof(D3DTextureDesc{}) - 32)
	_ = uint(32 - unsafe.Sizeof(D3DTextureDesc{}))
	_ = uint(unsafe.Alignof(D3DTextureDesc{}) - 8)
	_ = uint(8 - unsafe.Alignof(D3DTextureDesc{}))

	_ = uint(unsafe.Sizeof(ExternalNV12Out{}) - 32)
	_ = uint(32 - unsafe.Sizeof(ExternalNV12Out{}))
	_ = uint(unsafe.Alignof(ExternalNV12Out{}) - 4)
	_ = uint(4 - unsafe.Alignof(ExternalNV12Out{}))

	_ = uint(unsafe.Sizeof(VerticesHost{}) - 24)
	_ = uint(24 - unsafe.Sizeof(VerticesHost{}))

	_ = uint(unsafe.Sizeof(VerticesShared{}) - 24)
	_ = uint(24 - unsafe.Sizeof(VerticesShared{}))

	_ = uint(unsafe.Sizeof(CmdSetVertices{}) - 40)
	_ = uint(40 - unsafe.Sizeof(CmdSetVertices{}))

	_ = uint(unsafe.Sizeof(CmdNewImage{}) - 32)
	_ = uint(32 - unsafe.Sizeof(CmdNewImage{}))

	_ = uint(unsafe.Sizeof(CmdNewScreenImage{}) - 32)
	_ = uint(32 - unsafe.Sizeof(CmdNewScreenImage{}))

	_ = uint(unsafe.Sizeof(CmdDisposeImage{}) - 16)
	_ = uint(16 - unsafe.Sizeof(CmdDisposeImage{}))

	_ = uint(unsafe.Sizeof(CmdDisposeShader{}) - 16)
	_ = uint(16 - unsafe.Sizeof(CmdDisposeShader{}))

	_ = uint(unsafe.Sizeof(CmdDisposeSurface{}) - 16)
	_ = uint(16 - unsafe.Sizeof(CmdDisposeSurface{}))

	_ = uint(unsafe.Sizeof(PixelsRegion{}) - 24)
	_ = uint(24 - unsafe.Sizeof(PixelsRegion{}))

	_ = uint(unsafe.Sizeof(CmdWritePixels{}) - 16)
	_ = uint(16 - unsafe.Sizeof(CmdWritePixels{}))

	_ = uint(unsafe.Sizeof(DrawRegion{}) - 24)
	_ = uint(24 - unsafe.Sizeof(DrawRegion{}))

	_ = uint(unsafe.Sizeof(CmdDrawTriangles{}) - 80)
	_ = uint(80 - unsafe.Sizeof(CmdDrawTriangles{}))

	_ = uint(unsafe.Sizeof(CmdSetDamage{}) - 24)
	_ = uint(24 - unsafe.Sizeof(CmdSetDamage{}))

	_ = uint(unsafe.Sizeof(CmdClearDepth{}) - 32)
	_ = uint(32 - unsafe.Sizeof(CmdClearDepth{}))
)
