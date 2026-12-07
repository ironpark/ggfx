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

package render

import (
	"sync"
	"weak"
)

// weakRegistry holds weak pointers to entities of type T that own sweepable caches.
//
// Lock ordering invariant:
//
//	entity.mu -> registry.mu
//
// registry.mu is strictly a leaf lock: no callbacks or entity locks are ever acquired
// while registry.mu is held. To eliminate ABA races between sweep and concurrent
// re-registration, callers must hold entity.mu both when registering (add) and when
// unregistering (remove/removeValue) inside the visit callback passed to sweep.
type weakRegistry[T any] struct {
	mu        sync.Mutex
	entries   map[weak.Pointer[T]]struct{}
	lastSweep int64
}

// add inserts a weak reference to v into the registry.
// Callers must hold v's mutex and set v's registered flag before calling add.
func (r *weakRegistry[T]) add(v *T) {
	p := weak.Make(v)
	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[weak.Pointer[T]]struct{}{}
	}
	r.entries[p] = struct{}{}
	r.mu.Unlock()
}

// remove deletes p from the registry.
// Callers must hold the entity's mutex (enforcing entity.mu -> registry.mu) and clear
// the entity's registered flag before calling remove so a concurrent re-registration
// cannot be lost (no ABA race).
func (r *weakRegistry[T]) remove(p weak.Pointer[T]) {
	r.mu.Lock()
	delete(r.entries, p)
	if len(r.entries) == 0 {
		r.entries = nil
	}
	r.mu.Unlock()
}

// removeValue deletes the weak reference for v from the registry.
// Callers must hold v's mutex and clear v's registered flag before calling removeValue.
func (r *weakRegistry[T]) removeValue(v *T) {
	r.remove(weak.Make(v))
}

// len returns the number of entries currently tracked by the registry.
func (r *weakRegistry[T]) len() int {
	r.mu.Lock()
	n := len(r.entries)
	r.mu.Unlock()
	return n
}

// contains reports whether v is currently tracked by the registry.
func (r *weakRegistry[T]) contains(v *T) bool {
	p := weak.Make(v)
	r.mu.Lock()
	_, ok := r.entries[p]
	r.mu.Unlock()
	return ok
}

// sweep copies the registered weak pointers into a local slice under r.mu, releases r.mu,
// and calls visit for each live entity. Dead weak pointers (p.Value() == nil) are deleted
// in a single batch after the loop.
//
// If interval > 0 and now-r.lastSweep < interval, sweep returns immediately without scanning.
// Concurrent sweep calls are data-race free because each call owns its local snapshot slice.
func (r *weakRegistry[T]) sweep(now, interval int64, visit func(v *T, p weak.Pointer[T])) {
	r.mu.Lock()
	if (interval > 0 && now-r.lastSweep < interval) || len(r.entries) == 0 {
		r.mu.Unlock()
		return
	}
	if now > r.lastSweep {
		r.lastSweep = now
	}
	snapshot := make([]weak.Pointer[T], 0, len(r.entries))
	for p := range r.entries {
		snapshot = append(snapshot, p)
	}
	r.mu.Unlock()

	var dead []weak.Pointer[T]
	for _, p := range snapshot {
		v := p.Value()
		if v == nil {
			dead = append(dead, p)
			continue
		}
		visit(v, p)
	}

	if len(dead) > 0 {
		r.mu.Lock()
		for _, p := range dead {
			delete(r.entries, p)
		}
		if len(r.entries) == 0 {
			r.entries = nil
		}
		r.mu.Unlock()
	}
}
