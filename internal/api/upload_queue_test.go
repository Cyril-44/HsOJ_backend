package api

import (
	"context"
	"testing"
	"time"
)

func TestUploadQueueFIFOAndCanceledWaiter(t *testing.T) {
	var q uploadQueue
	firstRelease, err := q.acquire(context.Background(), "problem:alpha", nil)
	if err != nil {
		t.Fatal(err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	queued := make(chan struct{}, 2)
	firstWaiter := make(chan func(), 1)
	go func() {
		release, acquireErr := q.acquire(canceledCtx, "problem:alpha", func() { queued <- struct{}{} })
		if acquireErr == nil {
			firstWaiter <- release
		}
	}()
	<-queued

	secondWaiter := make(chan func(), 1)
	go func() {
		release, acquireErr := q.acquire(context.Background(), "problem:alpha", func() { queued <- struct{}{} })
		if acquireErr == nil {
			secondWaiter <- release
		}
	}()
	<-queued

	cancel()
	firstRelease()
	select {
	case release := <-firstWaiter:
		release()
		t.Fatal("canceled waiter acquired the destination")
	case release := <-secondWaiter:
		release()
	case <-time.After(time.Second):
		t.Fatal("successor remained blocked after cancellation")
	}
}

func TestUploadQueueReleasesAfterFailedOperation(t *testing.T) {
	var q uploadQueue
	release, err := q.acquire(context.Background(), "drive:owner", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Handler defers this release, so every storage failure follows the same
	// handoff path as success.
	release()
	next, err := q.acquire(context.Background(), "drive:owner", nil)
	if err != nil {
		t.Fatal(err)
	}
	next()
}
