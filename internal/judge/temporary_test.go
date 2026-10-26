package judge

import (
	"context"
	"github.com/google/uuid"
	"strings"
	"testing"
)

func TestTemporarySubmissionPinsOwnedFilesWithoutCreatingProblem(t *testing.T) {
	s, problems, _, owner, _, _, objects := newJudgeFixture(t)
	before := len(problems.ListProblems(owner))
	input, _ := objects.Put(context.Background(), owner, "", strings.Repeat("1", 2048), "text/plain")
	answer, _ := objects.Put(context.Background(), owner, "", "2\n", "text/plain")
	metadata := &TemporaryInput{TimeLimitMS: 120000, MemoryLimitKB: 262144, Checker: "token", Cases: []TemporaryCaseInput{{Name: "one", InputFileID: uuid.MustParse(input.ID), AnswerFileID: uuid.MustParse(answer.ID)}}}
	request := SubmissionInput{Actor: owner, Language: "python/3", SourceText: "print(2)", Temporary: metadata, IdempotencyKey: "temporary-fixture"}
	var job Job
	view, err := s.Create(context.Background(), request, func(_ context.Context, value Job) error { job = value; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !view.Temporary || view.ProblemID != uuid.Nil || view.ProblemSlug != "" || len(problems.ListProblems(owner)) != before {
		t.Fatal("temporary data created or exposed a problem")
	}
	if job.ProblemID != view.ID.String() || job.Tests[0].Input != input.ID || job.Tests[0].Answer != answer.ID || job.Limits.CPUMs != 120000 {
		t.Fatal("temporary job lost pinned data", job)
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	replay, err := s.Create(context.Background(), request, func(context.Context, Job) error { t.Fatal("duplicate job"); return nil })
	if err != nil || replay.ID != view.ID {
		t.Fatal("temporary replay failed", err)
	}
	if _, err := s.View(uuid.New(), view.ID); err != ErrSubmissionForbidden {
		t.Fatal("private temporary submission was visible", err)
	}
	public, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "public", Page: 1, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range public {
		if item.ID == view.ID {
			t.Fatal("temporary submission entered public plaza")
		}
	}
	results := JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: "accepted", CaseCount: 1, CaseResults: []CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Output: "2\n"}}}
	if err := s.ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	files, err := s.CaseFiles(owner, view.ID, view.CurrentRevision.ID, job.Tests[0].CaseID)
	if err != nil || len(files) < 3 {
		t.Fatal("temporary file descriptors missing", err)
	}
	if _, err := s.Rejudge(context.Background(), owner, view.ID, "repeat temporary test", func(_ context.Context, value Job) error {
		if value.Tests[0].Input != input.ID || value.Tests[0].Answer != answer.ID {
			t.Fatal("rejudge changed data")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	foreign, _ := objects.Put(context.Background(), uuid.New(), "", "secret", "text/plain")
	bad := *metadata
	bad.Cases = []TemporaryCaseInput{{Name: "foreign", InputFileID: uuid.MustParse(foreign.ID), AnswerFileID: uuid.MustParse(answer.ID)}}
	request.Temporary = &bad
	request.IdempotencyKey = "foreign"
	if _, err := s.Create(context.Background(), request, nil); err != ErrInvalidSubmission {
		t.Fatal("foreign temporary input accepted", err)
	}
}

func TestSubmissionMetricSortingPrecedesPagination(t *testing.T) {
	s, _, _, owner, _, _, _ := newJudgeFixture(t)
	ids := []uuid.UUID{}
	for i, metric := range []struct{ time, memory int64 }{{10, 100}, {4, 400}, {4, 200}} {
		var job Job
		view, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)", Reason: "sort fixture"}, func(_ context.Context, j Job) error { job = j; return nil })
		if err != nil {
			t.Fatal(err)
		}
		result := JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: "accepted", CaseCount: len(job.Tests), TotalTimeMS: metric.time * int64(len(job.Tests)), PeakMemoryKB: metric.memory}
		for n, item := range job.Tests {
			result.CaseResults = append(result.CaseResults, CaseResult{JobID: job.JobID, RunID: job.RunID, CaseID: item.CaseID, CaseNo: n + 1, Verdict: "accepted", TimeMS: metric.time, PeakMemoryKB: metric.memory})
		}
		if err := s.ApplyResult(result); err != nil {
			t.Fatal(i, err)
		}
		ids = append(ids, view.ID)
	}
	queued, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	order, err := ParseSubmissionSort("maxTimeMs:asc,peakMemoryKb:asc")
	if err != nil {
		t.Fatal(err)
	}
	first, total, err := s.ListPaged(owner, SubmissionQuery{ProblemSlug: "judge-task", Sort: order, Page: 1, PageSize: 2})
	if err != nil || total != 4 || len(first) != 2 || first[0].ID != ids[2] || first[1].ID != ids[1] {
		t.Fatal("multikey page order changed", first, total, err)
	}
	last, _, err := s.ListPaged(owner, SubmissionQuery{ProblemSlug: "judge-task", Sort: order, Page: 2, PageSize: 2})
	if err != nil || last[0].ID != ids[0] || last[1].ID != queued.ID {
		t.Fatal("missing metrics did not sort last", err)
	}
	for _, bad := range []string{"peakMemoryKb:asc,peakMemoryKb:desc", "source:asc", "totalTimeMs:unknown", "maxTimeMs"} {
		if _, err := ParseSubmissionSort(bad); err == nil {
			t.Fatal("invalid sort accepted", bad)
		}
	}
	hidden := []SubmissionView{{Submission: Submission{ID: uuid.New()}, ResultVisibility: "compile_only", CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, MaxTimeMS: 1}}, {Submission: Submission{ID: uuid.New()}, ResultVisibility: "compile_only", CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, MaxTimeMS: 100}}}
	sortSubmissionViews(hidden, order)
	once := hidden[0].ID
	hidden[0].CurrentRevision.MaxTimeMS = 10000
	sortSubmissionViews(hidden, order)
	if hidden[0].ID != once {
		t.Fatal("hidden results influenced sorting")
	}
}
