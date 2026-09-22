package store

import "sync"

// CheckpointMutex replaces a service's sync.RWMutex: it behaves identically
// but flags the service dirty on every write lock, giving uniform
// change detection without instrumenting each mutator.  Low-volume
// services checkpoint their whole document when this flags dirty.
type CheckpointMutex struct {
	mu    sync.RWMutex
	dirty bool
}

func (m *CheckpointMutex) Lock() {
	m.mu.Lock()
	m.dirty = true
}

func (m *CheckpointMutex) Unlock()  { m.mu.Unlock() }
func (m *CheckpointMutex) RLock()   { m.mu.RLock() }
func (m *CheckpointMutex) RUnlock() { m.mu.RUnlock() }

// SwapDirty reports whether the service changed since the last swap and
// clears the flag.  Callers export the document only when this returns
// true (a mutation landing between swap and export is caught by the next
// flush — the export is a monotone upsert).
func (m *CheckpointMutex) SwapDirty() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	dirty := m.dirty
	m.dirty = false
	return dirty
}
