package judge

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMatchesAdminListQueryAcrossPrivateAndTemporaryMetadata(t *testing.T) {
	created := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	from, before := created, created.Add(time.Second)
	user := uuid.New()
	view := SubmissionView{
		Submission:      Submission{ID: uuid.New(), UserID: user, ProblemSlug: "private-fixture", Language: "go", CreatedAt: created},
		CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, VerdictCode: "accepted"},
	}
	queries := []SubmissionQuery{
		{Q: "PRIVATE-FIX", UserIDs: []uuid.UUID{user}, Languages: []string{"go", "cpp"}, Statuses: []string{"accepted"}, CreatedFrom: &from, CreatedBefore: &before},
		{Q: view.ID.String()[:8]},
	}
	for _, query := range queries {
		if !matchesAdminListQuery(view, query) {
			t.Fatalf("admin query did not match private submission: %#v", query)
		}
	}
	view.Temporary = true
	view.ProblemSlug = ""
	view.ProblemTitle = "temporary-fixture"
	if !matchesAdminListQuery(view, SubmissionQuery{Q: "temporary-fixture", UserIDs: []uuid.UUID{user}, Statuses: []string{"accepted"}}) {
		t.Fatal("temporary submissions should use the same metadata filters")
	}
	if matchesAdminListQuery(view, SubmissionQuery{UserIDs: []uuid.UUID{uuid.New()}}) {
		t.Fatal("user filter matched a different submitter")
	}
}
