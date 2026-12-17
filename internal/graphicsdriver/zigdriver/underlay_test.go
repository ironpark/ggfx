package zigdriver

import (
	"sync/atomic"
	"testing"
)

func TestSyncPresentHooksLifecycle(t *testing.T) {
	g := &Graphics{}
	var ran1, ran2, ran3 atomic.Int32

	// Replacing a hook on the same surface keeps only the latest hook.
	g.setSyncPresentHook(1, func() { ran1.Add(1) })
	g.setSyncPresentHook(1, func() { ran2.Add(1) })
	g.setSyncPresentHook(2, func() { ran3.Add(1) })

	// Deleting a disposed surface's hook drops it before present.
	g.deleteSyncPresentHook(2)

	hooks := g.takeSyncPresentHooks(nil)
	if len(hooks) != 1 {
		t.Fatalf("takeSyncPresentHooks len = %d, want 1", len(hooks))
	}
	for _, fn := range hooks {
		fn()
	}
	if ran1.Load() != 0 || ran2.Load() != 1 || ran3.Load() != 0 {
		t.Fatalf("ran = (%d, %d, %d), want (0, 1, 0)", ran1.Load(), ran2.Load(), ran3.Load())
	}

	// Second take returns empty (one-shot).
	if again := g.takeSyncPresentHooks(nil); len(again) != 0 {
		t.Fatalf("second take len = %d, want 0", len(again))
	}

	// clearSyncPresentHooks discards all hooks (e.g. on submit failure).
	g.setSyncPresentHook(3, func() { ran1.Add(1) })
	g.clearSyncPresentHooks()
	if after := g.takeSyncPresentHooks(nil); len(after) != 0 {
		t.Fatalf("after clear len = %d, want 0", len(after))
	}
}
