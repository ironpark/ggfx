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

// Pure-Go sizing and trim policy for the pooled D3D11 ReadPixels staging texture.
// No _windows build suffix so tests run on every platform.

package directx

import "github.com/ironpark/ggfx/internal/recent"

const (
	minStagingTextureBytes = 64 * 1024
	maxStagingTextureBytes = 16 * 1024 * 1024
)

// stagingDimensions chooses the dimensions of the D3D11_USAGE_STAGING texture for a ReadPixels
// request of reqW x reqH RGBA8 pixels given the currently pooled dimensions curW x curH.
//
// If the request itself exceeds maxStagingTextureBytes, poolable is false and the caller must
// allocate and immediately release a one-off staging texture of (reqW, reqH). Otherwise poolable is
// true: an existing texture that already covers the request is reused as-is; a smaller texture
// grows monotonically to (max(curW, reqW), max(curH, reqH)) while that union fits within
// maxStagingTextureBytes, and reallocates to (reqW, reqH) when the monotonic union would exceed it.
func stagingDimensions(curW, curH, reqW, reqH int) (w, h int, poolable bool) {
	if reqW <= 0 || reqH <= 0 {
		return reqW, reqH, false
	}
	if uint64(reqW) > maxStagingTextureBytes/4 || uint64(reqH) > maxStagingTextureBytes/4 ||
		uint64(reqW)*uint64(reqH)*4 > maxStagingTextureBytes {
		return reqW, reqH, false
	}
	if curW >= reqW && curH >= reqH {
		return curW, curH, true
	}
	growW := max(curW, reqW)
	growH := max(curH, reqH)
	if uint64(growW) <= maxStagingTextureBytes/4 && uint64(growH) <= maxStagingTextureBytes/4 &&
		uint64(growW)*uint64(growH)*4 <= maxStagingTextureBytes {
		return growW, growH, true
	}
	return reqW, reqH, true
}

// shouldTrimStaging advances wUse and hUse by observing 0 for the ended frame and reports whether
// the currently pooled curW x curH staging texture should be released. Tracking width and height
// peaks separately prevents a texture grown monotonically for alternating aspect ratios (e.g.
// 512x64 and 64x512 -> 512x512) from being immediately trimmed at the end of the same frame, while
// still releasing idle staging VRAM completely once both recent peaks decay to 0.
func shouldTrimStaging(curW, curH int, wUse, hUse *recent.Peak) bool {
	if curW <= 0 || curH <= 0 {
		return false
	}
	wUse.ObserveNow(0)
	hUse.ObserveNow(0)
	maxW := wUse.Max()
	maxH := hUse.Max()
	if maxW <= 0 || maxH <= 0 {
		return true
	}
	curBytes := uint64(curW) * uint64(curH) * 4
	recentBytes := uint64(maxW) * uint64(maxH) * 4
	limit := max(min(recentBytes, maxStagingTextureBytes), minStagingTextureBytes)
	return curBytes > uint64(recent.ShrinkFactor)*limit
}
