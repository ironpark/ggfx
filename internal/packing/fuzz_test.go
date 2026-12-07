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

package packing

import (
	"image"
	"testing"
)

type liveAlloc struct {
	node *Node
	w, h int
}

func FuzzPageAllocFreeExtend(f *testing.F) {
	// Byte 0: bit 0 = overhang (0 or 1), bits 1..7 mod 10 + 1 = maxExp (maxSize in 2..1024).
	// Byte 1: low nibble = initWExp, high nibble = initHExp (mod maxExp+1).
	// Remaining bytes: 3-byte operations (opByte, wByte, hByte).
	//   op = opByte & 3: 0=Alloc, 1=AllocNoExtend, 2=Free, 3=RollbackExtension.

	// Seed 1: overhang=0, maxSize=16, init=(4,4), mix of Alloc, AllocNoExtend, RollbackExtension, Free.
	f.Add([]byte{
		(3 << 1) | 0, // maxExp=4 (16), overhang=0
		0x22,         // init=(4,4)
		0, 3, 3,      // Alloc(cur/2, cur/2)
		1, 1, 1, // AllocNoExtend(cur, cur) -> fails
		3, 1, 0, // RollbackExtension horizontal
		0, 1, 1, // Alloc(cur, cur) -> extends
		3, 1, 1, // RollbackExtension both
		2, 0, 0, // Free(0)
		1, 3, 3, // AllocNoExtend
		2, 0, 0, // Free(0)
	})

	// Seed 2: overhang=1, maxSize=32, init=(4,4), edge-allocated extension + rollback.
	f.Add([]byte{
		(4 << 1) | 1, // maxExp=5 (32), overhang=1
		0x22,         // init=(4,4)
		0, 1, 1,      // Alloc(4, 4) -> touches right & bottom edge
		3, 1, 1, // RollbackExtension (edgeAllocated=true path)
		1, 0, 0, // AllocNoExtend(1, 1) -> fails, page must not grow
		0, 2, 1, // Alloc(cur+1, cur) -> extends
		3, 0, 1, // RollbackExtension vertical
		0, 5, 0, // Alloc(maxSize+1, 1) -> fails
		2, 1, 0, // Free
		2, 0, 0, // Free
	})

	// Seed 3: overhang=1, maxSize=64, init=(8,8), interior allocs -> edgeAllocated=false rollback path.
	f.Add([]byte{
		(5 << 1) | 1, // maxExp=6 (64), overhang=1
		0x33,         // init=(8,8)
		0, 9, 8,      // Alloc(3, 2) interior
		3, 1, 0, // RollbackExtension (edgeAllocated=false)
		3, 0, 1, // RollbackExtension vertical (edgeAllocated=false)
		3, 1, 1, // RollbackExtension both (edgeAllocated=false)
		0, 1, 2, // Alloc(cur, cur+1) -> extends
		1, 9, 9, // AllocNoExtend
		2, 0, 0, // Free
	})

	// Seed 4: overhang=0, maxSize=64, non-square init=(4,32), asymmetric growth & rollback.
	f.Add([]byte{
		(5 << 1) | 0, // maxExp=6 (64), overhang=0
		0x52,         // init=(4,32)
		0, 0, 1,      // Alloc(1, 32)
		3, 2, 0, // RollbackExtension horizontal x4
		0, 4, 0, // Alloc(64, 1) -> extends horizontally
		1, 4, 4, // AllocNoExtend(64, 64) -> fails
		3, 0, 1, // RollbackExtension vertical
		2, 0, 0, // Free
		2, 0, 0, // Free
	})

	// Seed 5: overhang=1, maxSize=8, init=(1,1), minimum initial page size.
	f.Add([]byte{
		(2 << 1) | 1, // maxExp=3 (8), overhang=1
		0x00,         // init=(1,1)
		1, 0, 0,      // AllocNoExtend(1, 1)
		3, 1, 1, // RollbackExtension
		0, 0, 0, // Alloc(1, 1) -> extends
		0, 4, 0, // Alloc(8, 1) -> extends to 8
		2, 0, 0, // Free
		0, 4, 4, // Alloc(8, 8) -> fails (non-empty)
	})

	// Seed 6: overhang=0, maxSize=128, init=(128,128), already at maxSize.
	f.Add([]byte{
		(6 << 1) | 0, // maxExp=7 (128), overhang=0
		0x77,         // init=(128,128)
		0, 3, 3,      // Alloc(64, 64)
		1, 3, 3, // AllocNoExtend(64, 64)
		3, 1, 1, // RollbackExtension at maxSize
		0, 4, 4, // Alloc(128, 128) -> fails
		2, 0, 0, // Free
		2, 0, 0, // Free
	})

	// Seed 7: Issue #2584 style fragmentation with mixed Alloc, AllocNoExtend, Free, RollbackExtension.
	f.Add([]byte{
		(9 << 1) | 0, // maxExp=10 (1024), overhang=0
		0x55,         // init=(32,32)
		0, 25, 25,
		0, 35, 66,
		0, 25, 25,
		1, 25, 25,
		3, 1, 1,
		0, 15, 17,
		2, 0, 0,
		2, 1, 0,
		2, 0, 0,
		3, 1, 0,
		1, 25, 25,
	})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 2 {
			return
		}

		b0 := data[0]
		overhang := int(b0 & 1)
		maxExp := 1 + int((b0>>1)%10) // maxSize in [2, 1024]
		maxSize := 1 << maxExp

		b1 := data[1]
		initW := 1 << (int(b1&0x0F) % (maxExp + 1))
		initH := 1 << (int((b1>>4)&0x0F) % (maxExp + 1))

		p := NewPage(initW, initH, maxSize, overhang)
		var live []liveAlloc
		checkPageInvariants(t, p, live, maxSize, overhang)

		ops := data[2:]
		const maxOps = 128
		for step := 0; step < maxOps && len(ops) >= 3; step++ {
			opByte, wByte, hByte := ops[0], ops[1], ops[2]
			ops = ops[3:]

			curW, curH := p.Size()
			switch opByte & 0x03 {
			case 0: // Alloc
				w := decodeDim(wByte, curW, maxSize)
				h := decodeDim(hByte, curH, maxSize)

				var unprunedFit *Node
				if p.root != nil {
					unprunedFit = findUnpruned(p.root, w, h)
				}

				n := p.Alloc(w, h)
				afterW, afterH := p.Size()
				if afterW < curW || afterH < curH {
					t.Fatalf("step %d: Alloc(%d, %d) shrank page from (%d, %d) to (%d, %d)", step, w, h, curW, curH, afterW, afterH)
				}
				if unprunedFit != nil {
					if n == nil {
						t.Fatalf("step %d: Alloc(%d, %d) returned nil, but unpruned walk found room in %v", step, w, h, unprunedFit.region)
					}
					if afterW != curW || afterH != curH {
						t.Fatalf("step %d: Alloc(%d, %d) extended page from (%d, %d) to (%d, %d) despite existing room in %v", step, w, h, curW, curH, afterW, afterH, unprunedFit.region)
					}
					if !n.Region().In(unprunedFit.region) {
						t.Fatalf("step %d: Alloc(%d, %d) took %v outside first unpruned room %v", step, w, h, n.Region(), unprunedFit.region)
					}
				}
				if w > maxSize || h > maxSize {
					if n != nil {
						t.Fatalf("step %d: Alloc(%d, %d) succeeded past maxSize=%d", step, w, h, maxSize)
					}
				}
				if n == nil {
					// Whether oversized or within maxSize (extendAndAlloc rollback), a failed
					// Alloc must leave the page size identical to before the call.
					if afterW != curW || afterH != curH {
						t.Fatalf("step %d: failed Alloc(%d, %d) changed page size from (%d, %d) to (%d, %d)", step, w, h, curW, curH, afterW, afterH)
					}
				} else {
					live = append(live, liveAlloc{node: n, w: w, h: h})
				}

			case 1: // AllocNoExtend
				w := decodeDim(wByte, curW, maxSize)
				h := decodeDim(hByte, curH, maxSize)

				var wantFit bool
				if p.root != nil {
					wantFit = findUnpruned(p.root, w, h) != nil
				} else {
					wantFit = w <= curW && h <= curH
				}

				n := p.AllocNoExtend(w, h)
				afterW, afterH := p.Size()
				if afterW != curW || afterH != curH {
					t.Fatalf("step %d: AllocNoExtend(%d, %d) changed page size from (%d, %d) to (%d, %d)", step, w, h, curW, curH, afterW, afterH)
				}
				if (n != nil) != wantFit {
					t.Fatalf("step %d: AllocNoExtend(%d, %d) succeeded=%v, want %v", step, w, h, n != nil, wantFit)
				}
				if n != nil {
					live = append(live, liveAlloc{node: n, w: w, h: h})
				}

			case 2: // Free
				if len(live) == 0 {
					continue
				}
				idx := int(wByte) % len(live)
				p.Free(live[idx].node)
				live[idx] = live[len(live)-1]
				live = live[:len(live)-1]

				// Whenever the page becomes empty mid-sequence, verify full current-size reuse.
				if len(live) == 0 {
					checkPageInvariants(t, p, live, maxSize, overhang)
					pw, ph := p.Size()
					full := p.AllocNoExtend(pw, ph)
					if full == nil {
						t.Fatalf("step %d: after freeing all nodes, AllocNoExtend(%d, %d) failed", step, pw, ph)
					}
					wantRegion := image.Rect(overhang, overhang, pw+overhang, ph+overhang)
					if got := full.Region(); got != wantRegion {
						t.Fatalf("step %d: full-page AllocNoExtend region = %v, want %v", step, got, wantRegion)
					}
					p.Free(full)
				}

			case 3: // RollbackExtension
				runRollbackExtensionStep(t, step, p, live, maxSize, overhang, wByte, hByte)
			}

			checkPageInvariants(t, p, live, maxSize, overhang)
		}

		// Free all remaining live nodes in an order driven by the input bytes.
		var freeSeed byte
		if len(data) > 0 {
			freeSeed = data[len(data)-1]
		}
		for len(live) > 0 {
			idx := int(freeSeed) % len(live)
			freeSeed = freeSeed*31 + 17
			p.Free(live[idx].node)
			live[idx] = live[len(live)-1]
			live = live[:len(live)-1]
			checkPageInvariants(t, p, live, maxSize, overhang)
		}

		// After freeing all nodes, current-size AllocNoExtend and full maxSize x maxSize Alloc must succeed.
		curW, curH := p.Size()
		curFull := p.AllocNoExtend(curW, curH)
		if curFull == nil {
			t.Fatalf("after freeing all nodes, AllocNoExtend(%d, %d) failed", curW, curH)
		}
		if got, want := curFull.Region(), image.Rect(overhang, overhang, curW+overhang, curH+overhang); got != want {
			t.Fatalf("curFull.Region() = %v, want %v", got, want)
		}
		if pw, ph := p.Size(); pw != curW || ph != curH {
			t.Fatalf("AllocNoExtend(%d, %d) changed size to (%d, %d)", curW, curH, pw, ph)
		}
		p.Free(curFull)
		checkPageInvariants(t, p, nil, maxSize, overhang)

		maxFull := p.Alloc(maxSize, maxSize)
		if maxFull == nil {
			t.Fatalf("after freeing all nodes, Alloc(maxSize=%d, maxSize=%d) failed", maxSize, maxSize)
		}
		if got, want := maxFull.Region(), image.Rect(overhang, overhang, maxSize+overhang, maxSize+overhang); got != want {
			t.Fatalf("maxFull.Region() = %v, want %v", got, want)
		}
		if pw, ph := p.Size(); pw != maxSize || ph != maxSize {
			t.Fatalf("after Alloc(maxSize, maxSize), size = (%d, %d), want (%d, %d)", pw, ph, maxSize, maxSize)
		}
		checkPageInvariants(t, p, []liveAlloc{{node: maxFull, w: maxSize, h: maxSize}}, maxSize, overhang)

		p.Free(maxFull)
		checkPageInvariants(t, p, nil, maxSize, overhang)
	})
}

func runRollbackExtensionStep(t *testing.T, step int, p *Page, live []liveAlloc, maxSize, overhang int, wByte, hByte byte) {
	t.Helper()

	origW, origH := p.Size()
	if p.root == nil || (origW >= maxSize && origH >= maxSize) {
		// Nothing extendable (or root not initialized yet): exercise a failing Alloc instead
		// and verify it leaves the page completely unchanged.
		if len(live) > 0 {
			if n := p.Alloc(maxSize, maxSize); n != nil {
				t.Fatalf("step %d: Alloc(maxSize, maxSize) unexpectedly succeeded on non-empty page", step)
			}
		} else {
			if n := p.Alloc(maxSize+1, 1); n != nil {
				t.Fatalf("step %d: Alloc(maxSize+1, 1) unexpectedly succeeded", step)
			}
		}
		if pw, ph := p.Size(); pw != origW || ph != origH {
			t.Fatalf("step %d: failed Alloc changed size from (%d, %d) to (%d, %d)", step, origW, origH, pw, ph)
		}
		return
	}

	newW := origW << (wByte & 0x03)
	for newW > maxSize {
		newW /= 2
	}
	newH := origH << (hByte & 0x03)
	for newH > maxSize {
		newH /= 2
	}
	if newW == origW && newH == origH {
		if origW < maxSize {
			newW = origW * 2
		} else {
			newH = origH * 2
		}
	}

	// Snapshot state before extension.
	origRegions := make([]image.Rectangle, len(live))
	for i, ln := range live {
		origRegions[i] = ln.node.Region()
	}
	origArea, origNodes := p.UsedArea()
	origEmpty := p.IsEmpty()
	origAllocRegion := p.AllocatedRegion()

	rollback := p.extend(newW, newH)

	// Invariants must hold while extended.
	if pw, ph := p.Size(); pw != newW || ph != newH {
		t.Fatalf("step %d: after extend(%d, %d), size = (%d, %d)", step, newW, newH, pw, ph)
	}
	for i, ln := range live {
		if got := ln.node.Region(); got != origRegions[i] {
			t.Fatalf("step %d: extend moved live node %d from %v to %v", step, i, origRegions[i], got)
		}
	}
	checkPageInvariants(t, p, live, maxSize, overhang)

	// Simulate a failed allocation attempt (matching extendAndAlloc's contract before rollback).
	if n := alloc(p.root, newW+1, 1); n != nil {
		t.Fatalf("step %d: alloc(%d, 1) succeeded on %dx%d page", step, newW+1, newW, newH)
	}
	if len(live) > 0 {
		if n := alloc(p.root, newW, newH); n != nil {
			t.Fatalf("step %d: full-page alloc(%d, %d) succeeded on non-empty page", step, newW, newH)
		}
	}

	rollback()

	// Post-rollback state must exactly match the pre-extension snapshot.
	if pw, ph := p.Size(); pw != origW || ph != origH {
		t.Fatalf("step %d: after rollback, size = (%d, %d), want (%d, %d)", step, pw, ph, origW, origH)
	}
	for i, ln := range live {
		if got := ln.node.Region(); got != origRegions[i] {
			t.Fatalf("step %d: after rollback, live node %d region = %v, want %v", step, i, got, origRegions[i])
		}
	}
	if area, nodes := p.UsedArea(); area != origArea || nodes != origNodes {
		t.Fatalf("step %d: after rollback, UsedArea = (%d, %d), want (%d, %d)", step, area, nodes, origArea, origNodes)
	}
	if p.IsEmpty() != origEmpty {
		t.Fatalf("step %d: after rollback, IsEmpty = %v, want %v", step, p.IsEmpty(), origEmpty)
	}
	if got := p.AllocatedRegion(); got != origAllocRegion {
		t.Fatalf("step %d: after rollback, AllocatedRegion = %v, want %v", step, got, origAllocRegion)
	}
}

func decodeDim(b byte, cur, maxSize int) int {
	switch b {
	case 0:
		return 1
	case 1:
		return cur
	case 2:
		return cur + 1
	case 3:
		return max(1, cur/2)
	case 4:
		return maxSize
	case 5:
		return maxSize + 1
	case 6:
		return max(1, maxSize-1)
	default:
		return 1 + int(b-7)%(maxSize+2)
	}
}

func checkPageInvariants(t *testing.T, p *Page, live []liveAlloc, maxSize, overhang int) {
	t.Helper()

	pw, ph := p.Size()
	if !isPositivePowerOf2(pw) || !isPositivePowerOf2(ph) {
		t.Fatalf("page size (%d, %d) is not a positive power of 2", pw, ph)
	}
	if pw > maxSize || ph > maxSize {
		t.Fatalf("page size (%d, %d) exceeds maxSize %d", pw, ph, maxSize)
	}
	if p.Overhang() != overhang {
		t.Fatalf("page overhang = %d, want %d", p.Overhang(), overhang)
	}
	if p.IsEmpty() != (len(live) == 0) {
		t.Fatalf("IsEmpty() = %v, want %v (live=%d)", p.IsEmpty(), len(live) == 0, len(live))
	}

	pageBounds := image.Rect(0, 0, pw, ph)
	allocBounds := image.Rect(overhang, overhang, pw+overhang, ph+overhang)

	var expectedArea int64
	var unionLive image.Rectangle
	for i, ln := range live {
		r := ln.node.Region()
		if r.Dx() != ln.w || r.Dy() != ln.h {
			t.Fatalf("live[%d]: region %v has size (%d, %d), want (%d, %d)", i, r, r.Dx(), r.Dy(), ln.w, ln.h)
		}
		if !r.In(allocBounds) {
			t.Fatalf("live[%d]: region %v not contained in allocatable bounds %v (page=%dx%d, overhang=%d)", i, r, allocBounds, pw, ph, overhang)
		}
		// Non-overhang content area [Min, Max-overhang) must lie strictly within [0, pw) x [0, ph).
		if r.Dx() > overhang && r.Dy() > overhang {
			content := image.Rect(r.Min.X, r.Min.Y, r.Max.X-overhang, r.Max.Y-overhang)
			if !content.In(pageBounds) {
				t.Fatalf("live[%d]: content region %v (from %v, overhang=%d) not contained in page bounds %v", i, content, r, overhang, pageBounds)
			}
		}
		unionLive = unionLive.Union(r)
		expectedArea += int64(ln.w) * int64(ln.h)
	}

	wantAllocRegion := unionLive.Intersect(pageBounds)
	if ar := p.AllocatedRegion(); ar != wantAllocRegion {
		t.Fatalf("AllocatedRegion() = %v, want %v (union(live)=%v ∩ pageBounds=%v)", ar, wantAllocRegion, unionLive, pageBounds)
	}

	// All live allocated regions (including overhang) must be pairwise disjoint.
	for i := 0; i < len(live); i++ {
		ri := live[i].node.Region()
		for j := i + 1; j < len(live); j++ {
			rj := live[j].node.Region()
			if ri.Overlaps(rj) {
				t.Fatalf("live nodes %d (%v) and %d (%v) overlap", i, ri, j, rj)
			}
		}
	}

	usedArea, usedNodes := p.UsedArea()
	if usedArea != expectedArea || usedNodes != len(live) {
		t.Fatalf("UsedArea() = (%d, %d), want (%d, %d)", usedArea, usedNodes, expectedArea, len(live))
	}

	if p.root != nil {
		if p.root.parent != nil {
			t.Fatalf("root.parent is non-nil")
		}
		if p.root.region != allocBounds {
			t.Fatalf("root.region = %v, want %v", p.root.region, allocBounds)
		}
		seenUsed := make(map[*Node]struct{}, len(live))
		treeUsed := checkTreeNode(t, p.root, seenUsed)
		if treeUsed != len(live) {
			t.Fatalf("tree has %d used leaves, want %d", treeUsed, len(live))
		}
		for i, ln := range live {
			if _, ok := seenUsed[ln.node]; !ok {
				t.Fatalf("live[%d] (%p, region=%v) is not reachable as a used leaf from p.root", i, ln.node, ln.node.Region())
			}
		}
		checkFree(t, p.root)
	} else if len(live) != 0 {
		t.Fatalf("p.root is nil but %d live nodes exist", len(live))
	}
}

func checkTreeNode(t *testing.T, n *Node, seenUsed map[*Node]struct{}) int {
	t.Helper()

	if (n.child0 == nil) != (n.child1 == nil) {
		t.Fatalf("node %v has only one child", n.region)
	}
	if n.child0 == nil {
		if n.region.Dx() <= 0 || n.region.Dy() <= 0 {
			t.Fatalf("leaf node %v has non-positive dimensions (%d, %d)", n.region, n.region.Dx(), n.region.Dy())
		}
		if n.used {
			if _, dup := seenUsed[n]; dup {
				t.Fatalf("used leaf %p (%v) visited more than once in tree walk", n, n.region)
			}
			seenUsed[n] = struct{}{}
			return 1
		}
		return 0
	}
	if n.used {
		t.Fatalf("internal node %v is marked used", n.region)
	}
	if n.child0.parent != n || n.child1.parent != n {
		t.Fatalf("node %v has child with broken parent pointer", n.region)
	}
	if n.child0.canFree() && n.child1.canFree() {
		t.Fatalf("node %v has two free leaf children that were not collapsed", n.region)
	}
	r0, r1 := n.child0.region, n.child1.region
	if r0.Overlaps(r1) {
		t.Fatalf("sibling nodes %v and %v overlap", r0, r1)
	}
	if r0.Union(r1) != n.region {
		t.Fatalf("children %v U %v != parent %v", r0, r1, n.region)
	}
	a0 := int64(r0.Dx()) * int64(r0.Dy())
	a1 := int64(r1.Dx()) * int64(r1.Dy())
	ap := int64(n.region.Dx()) * int64(n.region.Dy())
	if a0+a1 != ap {
		t.Fatalf("children areas %d + %d != parent area %d for %v", a0, a1, ap, n.region)
	}
	return checkTreeNode(t, n.child0, seenUsed) + checkTreeNode(t, n.child1, seenUsed)
}
