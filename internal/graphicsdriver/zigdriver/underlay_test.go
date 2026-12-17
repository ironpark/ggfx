package zigdriver

import (
	"slices"
	"testing"
)

func TestSyncPresentHooksPerSurfaceFIFO(t *testing.T) {
	g := &Graphics{}
	var order []string

	// Multiple hooks on the same surface run in strict FIFO order (never overwrite).
	g.appendSyncPresentHook(1, func() { order = append(order, "s1-a") })
	g.appendSyncPresentHook(1, func() { order = append(order, "s1-b") })
	g.appendSyncPresentHook(2, func() { order = append(order, "s2-a") })
	g.appendSyncPresentHook(3, func() { order = append(order, "s3-a") })

	// Deleting a disposed surface drops only that surface's hooks.
	g.deleteSyncPresentHook(3)

	// Presenting surface 1 drains ONLY surface 1's hooks; surface 2 remains untouched.
	for _, fn := range g.takeSurfaceSyncHooks(1) {
		fn()
	}
	if !slices.Equal(order, []string{"s1-a", "s1-b"}) {
		t.Fatalf("after surface 1 present: order = %v, want [s1-a s1-b]", order)
	}
	if again := g.takeSurfaceSyncHooks(1); len(again) != 0 {
		t.Fatalf("surface 1 hooks not cleared: len = %d", len(again))
	}

	// Presenting surface 2 drains surface 2's hooks cleanly.
	for _, fn := range g.takeSurfaceSyncHooks(2) {
		fn()
	}
	if !slices.Equal(order, []string{"s1-a", "s1-b", "s2-a"}) {
		t.Fatalf("after surface 2 present: order = %v, want [s1-a s1-b s2-a]", order)
	}

	// takeAllSyncHooksOrdered drains remaining surfaces in deterministic ID order.
	order = order[:0]
	g.appendSyncPresentHook(20, func() { order = append(order, "20") })
	g.appendSyncPresentHook(5, func() { order = append(order, "5a") })
	g.appendSyncPresentHook(5, func() { order = append(order, "5b") })
	for _, fn := range g.takeAllSyncHooksOrdered() {
		fn()
	}
	if !slices.Equal(order, []string{"5a", "5b", "20"}) {
		t.Fatalf("ordered drain = %v, want [5a 5b 20]", order)
	}

	// clearSyncPresentHooks discards all hooks (e.g. on submit failure).
	g.appendSyncPresentHook(9, func() { order = append(order, "9") })
	g.clearSyncPresentHooks()
	if rem := g.takeAllSyncHooksOrdered(); len(rem) != 0 {
		t.Fatalf("after clear len = %d, want 0", len(rem))
	}
}
