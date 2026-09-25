package problem

import (
	"testing"

	"github.com/google/uuid"
)

// A failed flush must not drop the update: TakeDirtyEntities clears the
// dirty set, so the checkpoint layer requeues failed records and the next
// take exports them again.
func TestRequeueEntitiesRetriesFailedFlush(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	if _, err := service.CreateProblem(owner, problemInput("requeue-task", "traditional", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ProblemMetaUpdateRequest(owner, "requeue-task",
		ProblemMetaUpdate{Tags: &[]string{"dp"}}); err != nil {
		t.Fatal(err)
	}
	first := service.TakeDirtyEntities()
	if len(first) == 0 {
		t.Fatal("creation must dirty entities")
	}
	if again := service.TakeDirtyEntities(); len(again) != 0 {
		t.Fatal("dirty set must be empty after a take")
	}
	service.RequeueEntities(first)
	requeued := service.TakeDirtyEntities()
	if len(requeued) != len(first) {
		t.Fatalf("requeue must restore the dirty set: %d vs %d", len(requeued), len(first))
	}
	types := map[string]bool{}
	for _, record := range requeued {
		types[record.Type] = true
	}
	if !types["problem"] || !types["catalog"] {
		t.Fatalf("requeued kinds: %#v", types)
	}
}
