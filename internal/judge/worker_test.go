package judge

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestWorkerDefaultsToLongLivedReclaimWindow(t *testing.T) {
	w := New("jobs", "results", "group", "consumer")
	if w.ReclaimAfter != 2*time.Minute {
		t.Fatalf("unexpected reclaim window: %s", w.ReclaimAfter)
	}
}

// TestStubWorkerResultAppliesCleanly guards the production incident: the
// bundled stub worker used a PascalCase verdict ("SystemError") that
// validJobResult rejected, which surfaced as "invalid submission" and stopped
// the API result consumer.
func TestStubWorkerResultAppliesCleanly(t *testing.T) {
	service, identities, ownerID, _, caseIDs := newJudgeFixture(t)
	_ = identities
	created, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, ProblemSlug: "judge-task", Language: "python3",
		SourceText: "print(2)", IdempotencyKey: "stub-apply-once",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(TempRootPrefix, created.ID.String()))

	stored := service.items[created.ID]
	revision := stored.currentRevision()
	// The Create above already materialized /tmp/problem/<id>/1; build the
	// job for the same job id under revision 2's directory to avoid the
	// exclusive-create collision while keeping the case ids identical.
	buildRevision := revision
	buildRevision.RevisionNo = 2
	job, _, err := buildTempJob(stored,
		problem.Revision{TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144},
		problem.TestDataRevision{Groups: []problem.Group{{Cases: []problem.Case{
			{ID: uuid.MustParse(caseIDs[0]), Type: "traditional",
				Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2\n"}},
			{ID: uuid.MustParse(caseIDs[1]), Type: "traditional",
				Input: problem.Asset{Text: "3"}, ExpectedOutput: problem.Asset{Text: "4\n"}},
		}}}},
		buildRevision, "print(2)")
	if err != nil {
		t.Fatal(err)
	}
	worker := &Worker{}
	result, err := worker.Process(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	// The stub result must survive the full validation + application path.
	if err := service.ApplyResult(result); err != nil {
		t.Fatalf("stub worker result rejected: %v", err)
	}
	view, err := service.View(ownerID, created.ID)
	if err != nil || view.CurrentRevision.Verdict != "system_error" {
		t.Fatalf("stub verdict not applied: %#v %v", view.CurrentRevision, err)
	}
}
