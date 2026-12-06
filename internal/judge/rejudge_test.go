package judge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestRejudgeUsesLatestPublishedScoresAndRetainsHistory(t *testing.T) {
	s, owner, original, _ := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("Sub3", 1, "sum"), evenGroup("Sub4", 1, "group_min")})
	problems := s.problems.(*problem.Service)
	groups := []problem.DraftGroup{evenGroup("Sub3", 1, "sum"), evenGroup("Sub4", 1, "group_min")}
	groups[0].Score, groups[1].Score = 10, 10
	published, err := publishDataset(problems, owner, original.ProblemSlug, datasetInput{ExpectedVersion: 1, TypeCode: "traditional", SubtaskMode: true, Groups: groups, Reason: "correct scores"})
	if err != nil {
		t.Fatal(err)
	}
	// Unpublished scoring changes must not affect either kind of new run.
	groups[0].Score = 99
	if _, err := saveDatasetDraft(problems, owner, original.ProblemSlug, datasetInput{ExpectedVersion: 2, TypeCode: "traditional", SubtaskMode: true, Groups: groups, Reason: "unpublished scores"}); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: original.ProblemSlug, Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil || fresh.CurrentRevision.TestdataRevisionID != published.PublishedRevisionID {
		t.Fatalf("new submission used old data: %+v %v", fresh.CurrentRevision, err)
	}
	var jobs []Job
	updated, err := s.Rejudge(context.Background(), owner, original.ID, "use latest publication", capturePublisher(&jobs))
	if err != nil {
		t.Fatal(err)
	}
	if updated.CurrentRevision.TestdataRevisionID != published.PublishedRevisionID || updated.Revisions[0].TestdataRevisionID != original.CurrentRevision.TestdataRevisionID {
		t.Fatal("rejudge did not pin new data while retaining the old run")
	}
	job := jobs[0]
	results := []CaseResult{}
	for i, c := range job.Tests {
		results = append(results, CaseResult{JobID: job.JobID, RunID: job.RunID, CaseID: c.CaseID, CaseNo: i + 1, Verdict: "accepted", Score: 100, TimeMS: int64(i + 3)})
	}
	if err := s.ApplyResult(JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 2, CaseCount: len(results), Verdict: "accepted", Score: 100, TotalTimeMS: 7, CaseResults: results}); err != nil {
		t.Fatal(err)
	}
	view, _ := s.View(owner, original.ID)
	r := view.CurrentRevision
	if r.Score != 20 || r.MaxScore == nil || *r.MaxScore != 20 || r.SubtaskResults[0].MaxScore != 10 || r.SubtaskResults[1].MaxScore != 10 || r.MaxTimeMS != 4 || r.TotalTimeMS != 7 {
		t.Fatalf("new scoring/metrics: %+v", r)
	}
	if s.items[original.ID].revisions[0].scoreMeta.TotalMax != 200 {
		t.Fatal("rejudge changed historical scoring")
	}
}

func TestProblemRejudgeUsesProblemManagementAndAtomicPreparation(t *testing.T) {
	s, owner, view, _ := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "sum")})
	if count, err := s.RejudgeProblem(context.Background(), owner, view.ProblemSlug, "rejudge all"); err != nil || count != 1 {
		t.Fatalf("problem owner could not rejudge managed problem: count=%d err=%v", count, err)
	}
	identities := s.identities.(*testIdentities)
	if err := identities.SetRole(owner, "admin"); err != nil {
		t.Fatal(err)
	}
	second, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: view.ProblemSlug, Language: "python/3", SourceText: "print(3)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Cancellation must leave all runs and outbox entries untouched.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := len(s.pendingJobs)
	if _, err := s.RejudgeProblem(ctx, owner, view.ProblemSlug, "cancelled"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(s.items[view.ID].revisions) != 2 || len(s.items[second.ID].revisions) != 1 {
		t.Fatal("failed batch left a partial revision")
	}
	if len(s.pendingJobs) != before {
		t.Fatal("failed batch queued a job")
	}
	events, unsubscribe, err := s.Subscribe(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	count, err := s.RejudgeProblem(context.Background(), owner, view.ProblemSlug, "administrator batch")
	if err != nil || count != 2 || len(s.pendingJobs) != before+2 {
		t.Fatalf("batch count=%d err=%v", count, err)
	}
	for _, id := range []uuid.UUID{view.ID, second.ID} {
		if current := s.items[id].currentRevision(); current.RevisionNo != len(s.items[id].revisions) || current.RequestedBy != owner || current.Reason != "administrator batch" {
			t.Fatal("batch missing revision audit metadata")
		}
	}
	select {
	case event := <-events:
		if event.Type != "submission.rejudge_queued" {
			t.Fatal("batch did not notify live viewers")
		}
	default:
		t.Fatal("batch did not notify live viewers")
	}
}

func TestProblemManagerBulkRejudgeSkipsUnmanagedContestSubmissions(t *testing.T) {
	s, owner, view, _ := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "sum")})
	contestID := uuid.New()
	s.items[view.ID].ContestID = contestID
	s.SetContestVisibilitySource(&contestPolicyFixture{manager: uuid.New()})
	count, err := s.RejudgeProblem(context.Background(), owner, view.ProblemSlug, "problem manager rejudge")
	if err != nil || count != 0 || len(s.items[view.ID].revisions) != 1 || len(s.pendingJobs) != 0 {
		t.Fatalf("bulk problem rejudge crossed contest ownership: count=%d err=%v", count, err)
	}
}

func TestBatchChildCannotBeSharedOrRejudged(t *testing.T) {
	s, owner, view, _ := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "sum")})
	child := s.items[view.ID]
	child.BatchID = uuid.New()
	if _, err := s.UpdateSharing(context.Background(), owner, view.ID, SharingInput{ExpectedVersion: child.Sharing.Version, IsPublic: true, Reason: "share child"}); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("batch child sharing err=%v, want forbidden", err)
	}
	if _, err := s.Rejudge(context.Background(), owner, view.ID, "rejudge child", nil); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("batch child rejudge err=%v, want forbidden", err)
	}
	if count, err := s.RejudgeProblem(context.Background(), owner, view.ProblemSlug, "bulk rejudge"); err != nil || count != 0 {
		t.Fatalf("bulk rejudge included batch child: count=%d err=%v", count, err)
	}
}

func TestMaximumCaseTimeDerivedForHistoricalViews(t *testing.T) {
	s, _, _, owner, _, _, _ := newJudgeFixture(t)
	view, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "go", SourceText: "package main\nfunc main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Model an existing row written before maxTimeMs was introduced.
	r := &s.items[view.ID].revisions[0]
	r.TotalTimeMS = 35
	r.CaseResults = []CaseRecord{{TimeMS: 12}, {TimeMS: 23}, {TimeMS: 0}}
	before, _ := json.Marshal(s.items[view.ID].revisions)
	detail, _ := s.View(owner, view.ID)
	list, _, _ := s.ListPage(owner, SubmissionQuery{})
	if detail.CurrentRevision.MaxTimeMS != 23 || detail.Revisions[0].MaxTimeMS != 23 || list[0].CurrentRevision.MaxTimeMS != 23 {
		t.Fatal("historical detail or list did not derive maximum case time")
	}
	after, _ := json.Marshal(s.items[view.ID].revisions)
	if string(before) != string(after) {
		t.Fatal("reading metrics rewrote persisted history")
	}
}
