// Copyright 2014 Hajime Hoshi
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

package ggfx

import (
	"github.com/ironpark/ggfx/internal/atlas"
	"github.com/ironpark/ggfx/internal/builtinshader"
	"github.com/ironpark/ggfx/internal/graphicscommand"
	"github.com/ironpark/ggfx/internal/render"
)

// Filter represents the type of texture filter to be used when an image is magnified or minified.
type Filter int

const (
	// FilterNearest represents nearest (crisp-edged) filter
	FilterNearest Filter = Filter(builtinshader.FilterNearest)

	// FilterLinear represents linear filter
	FilterLinear Filter = Filter(builtinshader.FilterLinear)

	// FilterPixelated represents a pixelated filter.
	// FilterPixelated is similar to FilterNearest, but it preserves the pixelated appearance even when scaled to non-integer sizes.
	FilterPixelated Filter = Filter(builtinshader.FilterPixelated)
)

// DebugInfo is a struct to store debug info about the graphics.
//
// The graphics library in use is a window system's to know, through ggfx/host's CurrentDriver.
type DebugInfo struct {
	// TotalGPUImageMemoryUsageInBytes is the total image memory usage for GPU in bytes.
	// TotalGPUImageMemoryUsageInBytes is approximately the total memory usage for GPU.
	TotalGPUImageMemoryUsageInBytes int64

	// Flushes, Commands and Vertices count the command queue's flushes to
	// the GPU, the commands it ran and the vertices it sent, since the
	// program started; read twice, they give a rate.
	Flushes, Commands, Vertices int64
	// QueueBufferBytes is what the queue keeps between flushes for
	// vertices and indices, as large as the largest batch so far.
	QueueBufferBytes int64
	// DeferredUploadFlushes counts the frames that wrote pixels and drew
	// nothing: their pixels wait, up to 8 MiB of them, for a frame that
	// draws, instead of going to the GPU alone. Each is a submission
	// that did not happen.
	DeferredUploadFlushes int64

	// AtlasPages are the GPU images that images share, an atlas page each, and Isolated sums
	// the rest, one image's each, the screens among them.
	AtlasPages []AtlasPage
	Isolated   AtlasPage
	// ScreenBytes is what TotalGPUImageMemoryUsageInBytes counts for the screens, which on Metal
	// are the layer's drawables, counted by the window system's memory rather than as images.
	ScreenBytes int64

	// Driver is what the graphics driver holds on the GPU by its own count, to set beside what
	// the OS reports for the process.
	Driver DriverMemory
}

// DriverMemory is what the graphics driver holds on the GPU, in bytes and counts. Only the
// native Metal driver reports it so far; Reported is false with the others.
//
// What the OS charges a process for graphics can be far more than this: on Apple silicon the
// OS's own GPU driver keeps a working pool of 16 MiB blocks, some 270 MB, from a process's first
// render pass until a second or two after its last one, whatever the process draws. That pool
// is in no count here, DeviceAllocatedBytes included.
type DriverMemory struct {
	Reported bool

	// DeviceAllocatedBytes is all the graphics API says the device has allocated for the
	// process: textures, buffers and what else it made, the driver's and anyone else's using
	// the same device (Metal's currentAllocatedSize). 0 when the API does not say.
	DeviceAllocatedBytes int64

	// ImageBytes are the textures of the live offscreen images, depth attachments included,
	// and Images how many there are. The screens are the window system's.
	ImageBytes int64
	Images     int
	// ReleasedImageBytes are the textures of deallocated images that GPU work the driver has
	// not seen complete may still hold: an upper bound.
	ReleasedImageBytes int64

	// PooledBufferBytes are idle buffers the driver keeps for reuse, which it lets go of when
	// they stay unused.
	PooledBufferBytes int64
	PooledBuffers     int
	// InFlightBufferBytes are the buffers of GPU work the driver has not seen complete, as of
	// the last flush: they go to the pool at a later flush.
	InFlightBufferBytes int64
	InFlightBuffers     int
	InFlightSubmissions int

	// UploadArenaBytes is the buffer vertices and pixels are written into for the driver, and
	// ReadbackBufferBytes the one kept for reading pixels back.
	UploadArenaBytes    int64
	ReadbackBufferBytes int64

	// CommandBuffers counts the command buffers the driver has committed to the GPU since it
	// started; read twice, it tells whether anything was submitted in between. A frame that
	// draws nothing commits none. The OS's pool lasts for as long as a process keeps
	// committing: to give it back, commit nothing for two seconds.
	CommandBuffers int64
}

// AtlasPage is a GPU image some images share: its size in pixels, the bytes the GPU keeps for it,
// and how many pixels of it, and how many images, are in use. A page grows as images come and
// lets go only once all of them have gone.
type AtlasPage struct {
	Width, Height int
	Bytes         int64
	UsedPixels    int64
	Images        int
	Source        bool
	// Format is the page's format on the GPU: PixelFormatAlpha only where the driver has
	// alpha-only textures.
	Format PixelFormat
}

// ReadDebugInfo writes debug info (e.g. the GPU memory used by images) into a provided struct.
//
// ReadDebugInfo is concurrent-safe.
func ReadDebugInfo(d *DebugInfo) {
	d.TotalGPUImageMemoryUsageInBytes = atlas.TotalGPUImageMemoryUsageInBytes()
	d.Flushes, d.Commands, d.Vertices, d.QueueBufferBytes = graphicscommand.Counts()
	d.DeferredUploadFlushes = graphicscommand.DeferredUploadFlushes()
	d.AtlasPages, d.Isolated, d.ScreenBytes = d.AtlasPages[:0], AtlasPage{}, 0
	for _, b := range atlas.ReadBackendStats(nil) {
		bpp := int64(b.Format.BytesPerPixel())
		if b.HasDepth {
			bpp += 4 // 32-bit float depth attachment (D32F)
		}
		p := AtlasPage{Width: b.Width, Height: b.Height, Bytes: bpp * int64(b.InternalWidth) * int64(b.InternalHeight),
			UsedPixels: b.UsedArea, Images: b.Images, Source: b.Source, Format: PixelFormat(b.Format)}
		if b.Screen {
			d.ScreenBytes += p.Bytes
		}
		if !b.Atlas {
			d.Isolated.Bytes += p.Bytes
			d.Isolated.UsedPixels += p.UsedPixels
			d.Isolated.Images++
			continue
		}
		d.AtlasPages = append(d.AtlasPages, p)
	}
	d.Driver = DriverMemory{}
	if m, ok := render.DriverMemory(); ok {
		d.Driver = DriverMemory{
			Reported:             true,
			DeviceAllocatedBytes: m.DeviceAllocatedBytes,
			ImageBytes:           m.ImageBytes,
			Images:               m.Images,
			ReleasedImageBytes:   m.ReleasedImageBytes,
			PooledBufferBytes:    m.PooledBufferBytes,
			PooledBuffers:        m.PooledBuffers,
			InFlightBufferBytes:  m.InFlightBufferBytes,
			InFlightBuffers:      m.InFlightBuffers,
			InFlightSubmissions:  m.InFlightSubmissions,
			UploadArenaBytes:     m.UploadArenaBytes,
			ReadbackBufferBytes:  m.ReadbackBufferBytes,
			CommandBuffers:       m.CommandBuffers,
		}
	}
}
