// Copyright 2019 The Ebiten Authors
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

import "image"

var (
	ImageToBytes = imageToBytes
)

func (i *Image) AdjustedBoundsForTesting() image.Rectangle {
	return i.adjustedBounds()
}

func (g *GeoM) Elements32ForTesting() (a, b, c, d, tx, ty float32) {
	return g.elements32()
}
