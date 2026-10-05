package judge

import (
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// A failed flush must not drop the update: TakeDirtyEntities clears the
// dirty set, so the checkpoint layer requeues failed records and the next
// take exports them again.
func TestRequeueEntitiesRetriesFailedFlush(t *testing.T) {
	service, _, _, owner, _, _, _ := newJudgeFixture(t)
	slug := "requeue-" + uuid.NewString()[:8]
	store := service.problems.(interface {
		CreateProblem(uuid.UUID, problem.ProblemInput) (problem.ProblemDetail, error)
		PublishRevision(uuid.UUID, string, uuid.UUID, string) (problem.ProblemDetail, error)
		PublishTestdataDraft(uuid.UUID, string, problem.DraftInput) (problem.PublishResult, error)
	})
	created, err := store.CreateProblem(owner, problem.ProblemInput{
		Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Requeue"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishRevision(owner, slug, created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishTestdataDraft(owner, slug, problem.DraftInput{
		TypeCode: "traditional", Groups: []problem.DraftGroup{{
			Name: "g", ScoringType: "sum", Score: 100, Cases: []problem.DraftCase{{
				Type: "traditional",
				Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "1"},
			}},
		}}, Reason: "publish",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(t.Context(), SubmissionInput{
		Actor: owner, ProblemSlug: slug, Language: "python/3",
		SourceText: "print(1)", IdempotencyKey: "requeue-" + uuid.NewString(),
	}, nil); err != nil {
		t.Fatal(err)
	}
	first := service.TakeDirtyEntities()
	if len(first) == 0 {
		t.Fatal("submission must dirty entities")
	}
	if again := service.TakeDirtyEntities(); len(again) != 0 {
		t.Fatal("dirty set must be empty after a take")
	}
	service.RequeueEntities(first)
	if requeued := service.TakeDirtyEntities(); len(requeued) != len(first) {
		t.Fatalf("requeue must restore the dirty set: %d vs %d", len(requeued), len(first))
	}
}
