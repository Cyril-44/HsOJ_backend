package api

import (
	"context"
	"sync"
)

// uploadQueue serializes only the persistence portion of uploads for a single
// destination. Receiving, validation and remote fetching happen before entry.
// The queue is process-local; storage transactions still serialize writers
// across API instances.
type uploadQueue struct {
	mu      sync.Mutex
	locks   map[string]*uploadQueueLock
	ingress int
}

type uploadQueueLock struct {
	active  bool
	waiters []*uploadQueueWaiter
}

type uploadQueueWaiter struct{ ready chan struct{} }

const maxConcurrentUploadRequests = 4

func (q *uploadQueue) acquireIngress() (func(), bool) {
	q.mu.Lock()
	if q.ingress >= maxConcurrentUploadRequests {
		q.mu.Unlock()
		return nil, false
	}
	q.ingress++
	q.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { q.mu.Lock(); q.ingress--; q.mu.Unlock() }) }, true
}

// acquire returns a release function that must be called after storage
// preparation and commit have both completed.
func (q *uploadQueue) acquire(ctx context.Context, key string, onWait func()) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.mu.Lock()
	if q.locks == nil {
		q.locks = make(map[string]*uploadQueueLock)
	}
	lock := q.locks[key]
	if lock == nil {
		lock = &uploadQueueLock{}
		q.locks[key] = lock
	}
	if !lock.active {
		lock.active = true
		q.mu.Unlock()
		return q.releaseFunc(key, lock), nil
	}
	w := &uploadQueueWaiter{ready: make(chan struct{})}
	lock.waiters = append(lock.waiters, w)
	q.mu.Unlock()
	if onWait != nil {
		onWait()
	}

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			q.releaseGranted(key, lock)
			return nil, err
		}
		return q.releaseFunc(key, lock), nil
	case <-ctx.Done():
		q.mu.Lock()
		removed := false
		for i, queued := range lock.waiters {
			if queued == w {
				lock.waiters = append(lock.waiters[:i], lock.waiters[i+1:]...)
				removed = true
				break
			}
		}
		q.cleanupLocked(key, lock)
		q.mu.Unlock()
		if !removed { // Grant won the race with cancellation.
			q.releaseGranted(key, lock)
		}
		return nil, ctx.Err()
	}
}

func (q *uploadQueue) releaseFunc(key string, lock *uploadQueueLock) func() {
	var once sync.Once
	return func() { once.Do(func() { q.releaseGranted(key, lock) }) }
}

func (q *uploadQueue) releaseGranted(key string, lock *uploadQueueLock) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(lock.waiters) > 0 {
		next := lock.waiters[0]
		lock.waiters = lock.waiters[1:]
		close(next.ready)
		return
	}
	lock.active = false
	q.cleanupLocked(key, lock)
}

func (q *uploadQueue) cleanupLocked(key string, lock *uploadQueueLock) {
	if !lock.active && len(lock.waiters) == 0 {
		delete(q.locks, key)
	}
}
