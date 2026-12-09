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

package graphicscommand

import (
	"fmt"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// RunExternal runs f on the render thread with the driver, after every command queued so far, and
// waits for it. When dst is non-nil, its buffered pixel writes are flushed ahead of f, dst is
// verified to be live on the render thread, and its driver image is passed to f; when dst is nil,
// f receives nil as its image argument. f runs inside the driver's Begin and End, as the last
// operation of an intermediate flush: it may set vertices of its own, as no command of the queue
// runs after it in that batch.
func RunExternal(graphicsDriver graphicsdriver.Graphics, dst *Image, f func(graphicsdriver.Graphics, graphicsdriver.Image) error) error {
	if dst == nil {
		return RunExternalMulti(graphicsDriver, nil, func(g graphicsdriver.Graphics, _ []graphicsdriver.Image) error {
			return f(g, nil)
		})
	}
	return RunExternalMulti(graphicsDriver, []*Image{dst}, func(g graphicsdriver.Graphics, imgs []graphicsdriver.Image) error {
		return f(g, imgs[0])
	})
}

// RunExternalMulti is like RunExternal for multiple destination images in one command-queue flush.
// Each non-nil entry in dsts has its buffered pixel writes flushed ahead of f, is verified to be
// live on the render thread, and has its driver image passed at the same index in imgs.
func RunExternalMulti(graphicsDriver graphicsdriver.Graphics, dsts []*Image, f func(graphicsdriver.Graphics, []graphicsdriver.Image) error) error {
	for _, dst := range dsts {
		if dst != nil {
			dst.flushBufferedWritePixels()
		}
	}
	return theCommandQueueManager.flushWithBorrowed(graphicsDriver, func(g graphicsdriver.Graphics) error {
		if len(dsts) == 0 {
			return f(g, nil)
		}
		imgs := make([]graphicsdriver.Image, len(dsts))
		for i, dst := range dsts {
			if dst == nil {
				continue
			}
			if dst.state != proxyLive || dst.image == nil {
				return fmt.Errorf("%w: run-external dst image is not live", ErrInvalidProxyState)
			}
			imgs[i] = dst.image
		}
		return f(g, imgs)
	})
}
