// Copyright 2018 The Ebiten Authors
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

// Package packing offers a packing algorithm in 2D space.
package packing

import (
	"errors"
	"fmt"
	"image"
)

type Page struct {
	root     *Node
	width    int
	height   int
	maxSize  int
	overhang int
}

func isPositivePowerOf2(x int) bool {
	if x <= 0 {
		return false
	}
	return x&(x-1) == 0
}

// NewPage returns a new Page.
//
// A node can stick out of the page by overhang pixels at the right and the bottom edges. The
// first overhang columns and rows of the page are never allocated, so a node at the left or the
// top edge has as much empty space before it as a node next to another has after it: each node's
// overhang is the padding of the one beyond it, and the page's edge is the padding of the first.
func NewPage(initWidth, initHeight int, maxSize int, overhang int) *Page {
	if !isPositivePowerOf2(initWidth) {
		panic(fmt.Sprintf("packing: initWidth must be a positive power of 2 but %d", initWidth))
	}
	if !isPositivePowerOf2(initHeight) {
		panic(fmt.Sprintf("packing: initHeight must be a positive power of 2 but %d", initHeight))
	}
	if !isPositivePowerOf2(maxSize) {
		panic(fmt.Sprintf("packing: maxSize must be a positive power of 2 but %d", maxSize))
	}
	if overhang < 0 {
		panic(fmt.Sprintf("packing: overhang must not be negative but %d", overhang))
	}
	return &Page{
		width:    initWidth,
		height:   initHeight,
		maxSize:  maxSize,
		overhang: overhang,
	}
}

// inset is where the allocatable region starts on each axis: the empty columns and rows before
// the first node.
func (p *Page) inset() int { return p.overhang }

// Overhang returns how far a node can stick out of the page, as NewPage was given.
func (p *Page) Overhang() int { return p.overhang }

// allocatableSize returns the size of the region where nodes can be allocated.
func (p *Page) allocatableSize() (int, int) {
	return p.width + p.overhang, p.height + p.overhang
}

func (p *Page) IsEmpty() bool {
	if p.root == nil {
		return true
	}
	return !p.root.used && p.root.child0 == nil && p.root.child1 == nil
}

type Node struct {
	region image.Rectangle
	used   bool

	parent *Node
	child0 *Node
	child1 *Node

	// freeW and freeH bound what can be allocated under the node: no free leaf under it is wider
	// than freeW or taller than freeH. alloc skips a subtree by them without walking it.
	freeW int
	freeH int
}

// newLeaf returns a free leaf of region.
func newLeaf(region image.Rectangle, parent *Node) *Node {
	return &Node{
		region: region,
		parent: parent,
		freeW:  region.Dx(),
		freeH:  region.Dy(),
	}
}

// updateFree sets n's freeW and freeH from its own state and its children's.
func (n *Node) updateFree() {
	switch {
	case n.child0 != nil:
		n.freeW = max(n.child0.freeW, n.child1.freeW)
		n.freeH = max(n.child0.freeH, n.child1.freeH)
	case n.used:
		n.freeW, n.freeH = 0, 0
	default:
		n.freeW, n.freeH = n.region.Dx(), n.region.Dy()
	}
}

// updateFreeUp updates freeW and freeH of n and its ancestors, after n changed.
func (n *Node) updateFreeUp() {
	for ; n != nil; n = n.parent {
		n.updateFree()
	}
}

func (n *Node) canFree() bool {
	// By invariant, free() collapses any parent whose two children are both free leaves,
	// so an internal node always has at least one used descendant.
	return !n.used && n.child0 == nil && n.child1 == nil
}

func (n *Node) Region() image.Rectangle {
	return n.region
}

// square returns a float value indicating how much the given rectangle is close to a square.
// If the given rectangle is square, this return 1 (maximum value).
// Otherwise, this returns a value in [0, 1).
func square(width, height int) float64 {
	if width == 0 && height == 0 {
		return 0
	}
	if width <= height {
		return float64(width) / float64(height)
	}
	return float64(height) / float64(width)
}

// alloc allocates a node of width x height under n, the first that fits in the order of the tree.
func alloc(n *Node, width, height int) *Node {
	node := find(n, width, height)
	if node != nil {
		node.updateFreeUp()
	}
	return node
}

// find is alloc without the update of freeW and freeH above the node it returns.
func find(n *Node, width, height int) *Node {
	if n.freeW < width || n.freeH < height {
		return nil
	}
	if n.region.Dx() < width || n.region.Dy() < height {
		return nil
	}
	if n.used {
		return nil
	}
	if n.child0 == nil && n.child1 == nil {
		if n.region.Dx() == width && n.region.Dy() == height {
			n.used = true
			return n
		}
		if square(n.region.Dx()-width, n.region.Dy()) >= square(n.region.Dx(), n.region.Dy()-height) {
			// Split vertically
			n.child0 = newLeaf(image.Rect(n.region.Min.X, n.region.Min.Y, n.region.Min.X+width, n.region.Max.Y), n)
			n.child1 = newLeaf(image.Rect(n.region.Min.X+width, n.region.Min.Y, n.region.Max.X, n.region.Max.Y), n)
		} else {
			// Split horizontally
			n.child0 = newLeaf(image.Rect(n.region.Min.X, n.region.Min.Y, n.region.Max.X, n.region.Min.Y+height), n)
			n.child1 = newLeaf(image.Rect(n.region.Min.X, n.region.Min.Y+height, n.region.Max.X, n.region.Max.Y), n)
		}
		// Note: it now MUST fit, due to above preconditions (repeated here).
		if n.child0.region.Dx() < width || n.child0.region.Dy() < height {
			panic(fmt.Sprintf("packing: the newly created child node (%d, %d) unexpectedly does not contain the requested size (%d, %d)", n.child0.region.Dx(), n.child0.region.Dy(), width, height))
		}
		// Thus, alloc can't return nil, but it may do another split along the other dimension
		// to get a node with the exact size (width, height).
		node := find(n.child0, width, height)
		if node == nil {
			panic(fmt.Sprintf("packing: could not allocate the requested size (%d, %d) in the newly created child node (%d, %d)", width, height, n.child0.region.Dx(), n.child0.region.Dy()))
		}
		return node
	}
	if n.child0 == nil || n.child1 == nil {
		panic("packing: both two children must not be nil at alloc")
	}
	if node := find(n.child0, width, height); node != nil {
		return node
	}
	if node := find(n.child1, width, height); node != nil {
		return node
	}
	return nil
}

func (p *Page) Size() (int, int) {
	return p.width, p.height
}

func (p *Page) Alloc(width, height int) *Node {
	if width <= 0 || height <= 0 {
		panic("packing: width and height must > 0")
	}

	if p.root == nil {
		w, h := p.allocatableSize()
		in := p.inset()
		p.root = newLeaf(image.Rect(in, in, w, h), nil)
	}
	return p.extendAndAlloc(width, height)
}

// AllocNoExtend allocates a width x height region within the page's current size without
// extending the page, returning nil if it does not fit.
func (p *Page) AllocNoExtend(width, height int) *Node {
	if width <= 0 || height <= 0 {
		panic("packing: width and height must > 0")
	}
	if p.root == nil {
		w, h := p.allocatableSize()
		in := p.inset()
		p.root = newLeaf(image.Rect(in, in, w, h), nil)
	}
	return alloc(p.root, width, height)
}

func (p *Page) Free(node *Node) {
	p.free(node).updateFreeUp()
}

// free is Free without the update of freeW and freeH, which the node it returns and its ancestors
// need.
func (p *Page) free(node *Node) *Node {
	if node.child0 != nil || node.child1 != nil {
		panic("packing: can't free the node including children")
	}
	node.used = false
	if node.parent == nil {
		return node
	}
	if node.parent.child0 == nil || node.parent.child1 == nil {
		panic("packing: both two children must not be nil at Free: double free happened?")
	}
	if node.parent.child0.canFree() && node.parent.child1.canFree() {
		node.parent.child0 = nil
		node.parent.child1 = nil
		return p.free(node.parent)
	}
	return node
}

var (
	errSkipAll      = errors.New("skip all")
	errSkipChildren = errors.New("skip children")
)

func walk(n *Node, f func(n *Node) error) error {
	if err := f(n); err != nil {
		if errors.Is(err, errSkipChildren) {
			return nil
		}
		return err
	}
	if n.child0 != nil {
		if err := walk(n.child0, f); err != nil {
			return err
		}
	}
	if n.child1 != nil {
		if err := walk(n.child1, f); err != nil {
			return err
		}
	}
	return nil
}

func (p *Page) extendAndAlloc(width, height int) *Node {
	if n := alloc(p.root, width, height); n != nil {
		return n
	}

	if width > p.maxSize || height > p.maxSize {
		return nil
	}
	if p.width >= p.maxSize && p.height >= p.maxSize {
		return nil
	}

	// (1, 0), (0, 1), (2, 0), (1, 1), (0, 2), (3, 0), (2, 1), (1, 2), (0, 3), ...
	for i := 1; ; i++ {
		for j := 0; j <= i; j++ {
			newWidth := p.width
			for k := 0; k < i-j; k++ {
				newWidth *= 2
			}
			newHeight := p.height
			for k := 0; k < j; k++ {
				newHeight *= 2
			}

			if newWidth > p.maxSize || newHeight > p.maxSize {
				if newWidth > p.maxSize && newHeight > p.maxSize {
					panic(fmt.Sprintf("packing: too big extension: allocating size: (%d, %d), current size: (%d, %d), new size: (%d, %d), (i, j): (%d, %d), max size: %d", width, height, p.width, p.height, newWidth, newHeight, i, j, p.maxSize))
				}
				continue
			}
			if newWidth < width || newHeight < height {
				continue
			}

			rollback := p.extend(newWidth, newHeight)
			if n := alloc(p.root, width, height); n != nil {
				return n
			}
			rollback()

			// If the allocation failed even with a maximized page, give up the allocation.
			if newWidth >= p.maxSize && newHeight >= p.maxSize {
				return nil
			}
		}
	}
}

func (p *Page) extend(newWidth int, newHeight int) func() {
	allocatableWidth, allocatableHeight := p.allocatableSize()
	newAllocatableWidth, newAllocatableHeight := newWidth+p.overhang, newHeight+p.overhang
	growX := newWidth > p.width
	growY := newHeight > p.height

	var edgeNodes []*Node
	var edgeAllocated bool
	if p.root != nil {
		_ = walk(p.root, func(n *Node) error {
			if (!growX || n.region.Max.X < allocatableWidth) && (!growY || n.region.Max.Y < allocatableHeight) {
				return errSkipChildren
			}
			if n.used {
				edgeAllocated = true
				return errSkipAll
			}
			edgeNodes = append(edgeNodes, n)
			return nil
		})
	}

	var rollback func()
	in := p.inset()

	if edgeAllocated {
		// As there is at least one allocated on the edge.
		// Extend the page by simply adding a region.

		origRoot := p.root
		origRootCloned := *p.root

		// Extend the page in the vertical direction.
		if newHeight-p.height > 0 {
			upper := p.root
			lower := newLeaf(image.Rect(in, allocatableHeight, allocatableWidth, newAllocatableHeight), nil)
			p.root = &Node{
				region: image.Rect(in, in, allocatableWidth, newAllocatableHeight),
				child0: upper,
				child1: lower,
			}
			upper.parent = p.root
			lower.parent = p.root
			p.root.updateFree()
		}

		// Extend the page in the horizontal direction.
		if newWidth-p.width > 0 {
			left := p.root
			right := newLeaf(image.Rect(allocatableWidth, in, newAllocatableWidth, newAllocatableHeight), nil)
			p.root = &Node{
				region: image.Rect(in, in, newAllocatableWidth, newAllocatableHeight),
				child0: left,
				child1: right,
			}
			left.parent = p.root
			right.parent = p.root
			p.root.updateFree()
		}

		origWidth, origHeight := p.width, p.height
		rollback = func() {
			p.width = origWidth
			p.height = origHeight
			// The node address must not be changed, so use the original root node's pointer (#2584).
			// As the root node might be modified, restore the content by the cloned content.
			p.root = origRoot
			*p.root = origRootCloned
		}
	} else {
		// Extend the page by extending edge nodes.
		type savedEdge struct {
			node *Node
			maxX int
			maxY int
		}

		origWidth, origHeight := p.width, p.height
		saved := make([]savedEdge, len(edgeNodes))

		for i, n := range edgeNodes {
			saved[i] = savedEdge{node: n, maxX: n.region.Max.X, maxY: n.region.Max.Y}
			if growX && n.region.Max.X == allocatableWidth {
				n.region.Max.X = newAllocatableWidth
			}
			if growY && n.region.Max.Y == allocatableHeight {
				n.region.Max.Y = newAllocatableHeight
			}
		}
		// walk recorded parents before children and every ancestor of an edge node also touches
		// the edge, so reverse order updates every child before its parent.
		for i := len(edgeNodes) - 1; i >= 0; i-- {
			edgeNodes[i].updateFree()
		}

		rollback = func() {
			p.width = origWidth
			p.height = origHeight
			for i := len(saved) - 1; i >= 0; i-- {
				s := saved[i]
				s.node.region.Max.X = s.maxX
				s.node.region.Max.Y = s.maxY
				s.node.updateFree()
			}
		}
	}

	p.width = newWidth
	p.height = newHeight

	return rollback
}

// UsedArea is how many pixels the page's allocated nodes cover, and how many are allocated.
func (p *Page) UsedArea() (area int64, nodes int) {
	if p.root == nil {
		return 0, 0
	}
	_ = walk(p.root, func(n *Node) error {
		if n.used {
			area += int64(n.region.Dx()) * int64(n.region.Dy())
			nodes++
			return errSkipChildren
		}
		return nil
	})
	return area, nodes
}
