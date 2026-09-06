package judge

import (
	"testing"
	"time"
)

func TestWorkerDefaultsToLongLivedReclaimWindow(t *testing.T) {
	w := New("jobs", "results", "group", "consumer")
	if w.ReclaimAfter != 2*time.Minute {
		t.Fatalf("unexpected reclaim window: %s", w.ReclaimAfter)
	}
}
